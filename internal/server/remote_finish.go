package server

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/session"
	"github.com/tomasz-tomczyk/crit/internal/share"
)

// remoteWatchRetry is how long the remote-finish watcher waits before it
// looks again after the review was not shared, its target used proxy_auth,
// or crit-web failed.
var remoteWatchRetry = 30 * time.Second

// watchRemoteFinish runs while a review-cycle client waits for a Finish. If
// the review is shared, it polls crit-web's status endpoint; a response
// there from someone other than the sharer finishes the review here, with
// the same prompt a local Finish gives, naming who responded. It stops when
// ctx ends, which handleReviewCycle does when it returns.
//
// Responses the session already has when the wait starts never end it, so a
// response the reviewer pulled in the browser in the meantime still does.
func (s *Server) watchRemoteFinish(ctx context.Context, sess *Session) {
	known := share.KnownResponseIDs(sess.Responses())
	for ctx.Err() == nil {
		opts, ok := s.remoteWaitOptions(sess, known)
		if !ok {
			if sleepOrDone(ctx, remoteWatchRetry) {
				return
			}
			continue
		}
		got, err := share.WaitForRemoteResponse(ctx, opts)
		if err == nil {
			if s.finishFromRemote(sess, got) {
				return
			}
			// Another client finished for it, or it could not finish the
			// round: skip it and keep waiting for a newer one.
			known[got.ID] = true
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, share.ErrRemoteFinishUnsupported) {
			log.Printf("crit-web: %v; only a local Finish ends this round", err)
			return
		}
		log.Printf("Warning: watching crit-web for a response: %v", err)
		if sleepOrDone(ctx, remoteWatchRetry) {
			return
		}
	}
}

// remoteWaitOptions is the status poll for the session's shared review. ok
// is false when there is nothing the daemon can poll: the review is not
// shared, or its instance sits behind proxy_auth (only the browser can
// reach it).
func (s *Server) remoteWaitOptions(sess *Session, known map[string]bool) (share.WaitOptions, bool) {
	hostedURL := sess.GetSharedURL()
	if tokenFromHostedURL(hostedURL) == "" {
		return share.WaitOptions{}, false
	}
	target, err := s.targetForRequest("")
	if err != nil || target.ProxyAuth {
		return share.WaitOptions{}, false
	}
	return share.WaitOptions{
		ShareURL:     hostedURL,
		ShareBaseURL: target.URL,
		AuthToken:    target.Auth.Token,
		Known:        known,
		Interval:     s.remotePollInterval,
	}, true
}

// finishFromRemote finishes the review for a response submitted on
// crit-web and reports whether it published a finish. It pulls the
// reviewer's comments and the response first, so the prompt lists them and
// the response is the one recorded; no local response is added. Two waiting
// clients can both see the response: the first one finishes, the other
// skips it.
func (s *Server) finishFromRemote(sess *Session, got share.StatusResponse) bool {
	if !s.claimRemoteFinish(got.ID) {
		return false
	}
	if _, _, err := s.pullAndMergeRemoteComments(); err != nil {
		log.Printf("Warning: pulling the crit-web response: %v", err)
	}
	if err := sess.SyncWriteFiles(); err != nil {
		log.Printf("Warning: writing review file before a remote finish: %v", err)
	}
	response, ok := responseByExternalID(sess.Responses(), got.ID)
	if !ok {
		// The pull failed: describe the response from the status poll.
		response = responseFromStatus(got)
	}
	decision := finishDecision{State: got.State, Summary: response.Body, Responder: got.Responder()}

	newComments := sess.NewCommentCount()
	unresolved := sess.UnresolvedCommentCount()
	stats := s.buildSessionStats(sess)
	finish, err := s.renderFinish(sess, decision, stats)
	if err == nil && finish.Problem != nil {
		err = errors.New(finish.Problem.String())
	}
	if err != nil {
		// The reviewer can still finish here, where the page shows the problem.
		log.Printf("Warning: a response on crit-web could not finish the review: %v", err)
		return false
	}
	payload := s.prepareFinish(sess, finish, decision, response, stats, unresolved)
	s.publishFinish(sess, payload, decision.approved(), newComments)
	return true
}

// responseFromStatus is the response a remote finish reports when the pull
// did not bring it into the review file. The status poll has no summary.
func responseFromStatus(got share.StatusResponse) session.Response {
	return session.Response{
		ID:          "web_" + got.ID,
		ReviewRound: got.Round,
		State:       got.State,
		Author:      got.Author,
		AuthorType:  got.AuthorType,
		UserID:      got.AuthorUserID,
		SubmittedAt: got.SubmittedAt,
		ExternalID:  got.ID,
		Origin:      session.ResponseOriginWeb,
	}
}

// claimRemoteFinish reports whether this call is the first to finish for
// the crit-web response id.
func (s *Server) claimRemoteFinish(id string) bool {
	s.remoteFinishMu.Lock()
	defer s.remoteFinishMu.Unlock()
	if s.remoteFinishedIDs == nil {
		s.remoteFinishedIDs = make(map[string]bool)
	}
	if s.remoteFinishedIDs[id] {
		return false
	}
	s.remoteFinishedIDs[id] = true
	return true
}

func responseByExternalID(responses []session.Response, externalID string) (session.Response, bool) {
	for _, r := range responses {
		if r.ExternalID == externalID {
			return r, true
		}
	}
	return session.Response{}, false
}

// sleepOrDone waits d and reports whether ctx ended first.
func sleepOrDone(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return true
	case <-t.C:
		return false
	}
}
