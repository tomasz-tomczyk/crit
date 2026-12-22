package share

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/clicmd"
	"github.com/tomasz-tomczyk/crit/internal/comment"
	"github.com/tomasz-tomczyk/crit/internal/config"
	"github.com/tomasz-tomczyk/crit/internal/prompt"
	"github.com/tomasz-tomczyk/crit/internal/review"
	"github.com/tomasz-tomczyk/crit/internal/session"
)

// waitFlags are the remote-finish flags of `crit fetch` and `crit share`.
type waitFlags struct {
	wait    bool
	timeout time.Duration
	until   map[string]bool
}

// parseWaitFlag reads --wait, --timeout <duration> or --until <states> at
// args[i]. It reports how many args it used; 0 means args[i] is not a wait
// flag. --timeout and --until without --wait are an error (checked by
// validate).
func (wf *waitFlags) parseWaitFlag(args []string, i int) (int, error) {
	switch args[i] {
	case "--wait":
		wf.wait = true
		return 1, nil
	case "--timeout":
		val, err := clicmd.RequireFlagValue(args, i, args[i])
		if err != nil {
			return 0, err
		}
		d, err := time.ParseDuration(val)
		if err != nil || d <= 0 {
			return 0, clicmd.Usage(fmt.Sprintf("Error: invalid --timeout %q (use a duration such as 30m or 2h)", val))
		}
		wf.timeout = d
		return 2, nil
	case "--until":
		val, err := clicmd.RequireFlagValue(args, i, args[i])
		if err != nil {
			return 0, err
		}
		until, err := ParseUntilStates(val)
		if err != nil {
			return 0, clicmd.Usage("Error: " + err.Error())
		}
		wf.until = until
		return 2, nil
	}
	return 0, nil
}

func (wf waitFlags) validate() error {
	if !wf.wait && (wf.timeout > 0 || len(wf.until) > 0) {
		return clicmd.Usage("Error: --timeout and --until need --wait")
	}
	return nil
}

// remoteWait is one `--wait`: the review to watch and how the agent starts
// the next round.
type remoteWait struct {
	critPath  string
	target    config.ShareTarget
	flags     waitFlags
	nextRound string
	// known overrides the responses that cannot end the wait. `crit share
	// --wait` takes them before its share pulls, so a response pulled by the
	// share itself still ends the wait. Nil means the review file's.
	known map[string]bool
}

// run blocks until someone other than the sharer responds on crit-web, then
// pulls their comments and responses and prints what a local Finish prints:
// "approved: <bool>" on stderr and the finish prompt on stdout.
func (rw remoteWait) run() error {
	cj, err := review.LoadCritJSON(rw.critPath)
	if err != nil {
		return fmt.Errorf("reading review file: %w", err)
	}
	if cj.ShareURL == "" {
		return clicmd.Usage("Error: no share URL in review file. Run `crit share` first.")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Fprintf(os.Stderr, "Waiting for a response on %s\n", cj.ShareURL)
	got, err := WaitForRemoteResponse(ctx, WaitOptions{
		ShareURL:     cj.ShareURL,
		ShareBaseURL: rw.target.URL,
		AuthToken:    rw.target.Auth.Token,
		Known:        rw.knownIDs(cj),
		Until:        rw.flags.until,
		Timeout:      rw.flags.timeout,
	})
	if err != nil {
		return rw.waitError(cj.ShareURL, err)
	}
	if err := session.WithShareLock(rw.critPath, rw.pull); err != nil {
		return err
	}
	cj, err = review.LoadCritJSON(rw.critPath)
	if err != nil {
		return fmt.Errorf("reading review file: %w", err)
	}
	return rw.printFinish(os.Stdout, cj, got)
}

func (rw remoteWait) knownIDs(cj session.CritJSON) map[string]bool {
	if rw.known != nil {
		return rw.known
	}
	return KnownResponseIDs(cj.Responses)
}

func (rw remoteWait) waitError(shareURL string, err error) error {
	switch {
	case errors.Is(err, ErrWaitTimeout):
		return clicmd.ExitError{Code: 1, Err: fmt.Errorf("no response on %s within %s", shareURL, rw.flags.timeout)}
	case errors.Is(err, ErrShareUnauthorized):
		handleShareAuthError(rw.target.URL)
		return clicmd.ExitError{Code: 1, Err: errors.New("exit")}
	case errors.Is(err, ErrShareNotFound):
		return errors.New("the shared review no longer exists on crit-web")
	case errors.Is(err, context.Canceled):
		return clicmd.ExitError{Code: 130, Err: errors.New("stopped waiting")}
	}
	return err
}

// pull merges the review's comments and responses from crit-web, like
// `crit fetch` without its output.
func (rw remoteWait) pull() error {
	cj, err := review.LoadCritJSON(rw.critPath)
	if err != nil {
		return fmt.Errorf("reading review file: %w", err)
	}
	fetched, err := fetchWebCommentsForReview(cj.ShareURL, rw.target.URL, cj, rw.target.Auth.Token)
	if err != nil {
		return fmt.Errorf("fetching remote comments: %w", err)
	}
	return mergeFetchedComments(rw.critPath, fetched)
}

func (rw remoteWait) printFinish(out io.Writer, cj session.CritJSON, got StatusResponse) error {
	ctx := remoteFinishContext(rw.critPath, cj, got, rw.nextRound)
	finish := renderRemoteFinish(ctx)
	if finish.Problem != nil {
		return fmt.Errorf("rendering the finish prompt: %s", finish.Problem)
	}
	fmt.Fprintf(os.Stderr, "approved: %v\n", ctx.Approved)
	fmt.Fprint(out, finish.Prompt)
	return nil
}

// renderRemoteFinish renders the finish prompt with the user's prompt
// templates, using project prompts only when they are trusted. The daemon
// refuses to finish while project prompts are untrusted; here there is no
// page to ask on, so it falls back to the global prompts and says so.
func renderRemoteFinish(ctx prompt.Context) prompt.FinishResult {
	projectDir, _ := os.Getwd()
	if root := repoRootIn(projectDir); root != "" {
		projectDir = root
	}
	homeDir, _ := os.UserHomeDir()
	global, project := config.LoadPromptMaps(projectDir)
	_, projectHooks := config.LoadHookMaps(projectDir)
	trust, err := prompt.EvaluateTrust(projectDir, project, projectHooks)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: evaluating project prompt trust: %v\n", err)
	}
	if trust.Untrusted {
		fmt.Fprintln(os.Stderr, "Warning: project prompts or hooks are not trusted yet, so the global prompts were used; run crit and choose a trust option to use them")
	}
	return prompt.RenderFinish(global, project, projectDir, homeDir, trust.UseProject, ctx)
}

// remoteFinishContext is the prompt context of a finish that came from
// crit-web: got's state, the summary of the pulled response, and the review
// file's comments.
func remoteFinishContext(critPath string, cj session.CritJSON, got StatusResponse, nextRound string) prompt.Context {
	reviewPath := session.ReviewPathsFor(critPath).Review
	quoted := clicmd.ShellQuoteArg(reviewPath)
	unresolved := comment.ListCommentsFromCritJSON(cj, true)
	all := comment.ListCommentsFromCritJSON(cj, false)
	ctx := prompt.Context{
		ReviewPath:          reviewPath,
		CommentsCmd:         "crit comments --json " + quoted,
		CommentsAllCmd:      "crit comments --json --all " + quoted,
		NextRoundCmd:        nextRound,
		Mode:                remotePromptMode(cj),
		UnresolvedCount:     len(unresolved),
		TotalCount:          len(all),
		FilesWithComments:   filesOf(unresolved),
		Approved:            got.State == session.ResponseApproved,
		State:               got.State,
		Summary:             pulledSummary(cj, got.ID),
		Responder:           got.Responder(),
		InternalSessionMode: "files",
	}
	if isPlanReviewPath(critPath) {
		ctx.InternalSessionMode = "plan"
	}
	if len(unresolved) > 0 {
		if b, err := json.Marshal(unresolved); err == nil {
			ctx.CommentsUnresolvedJSON = string(b)
		}
	}
	if len(all) > 0 {
		if b, err := json.Marshal(all); err == nil {
			ctx.CommentsJSON = string(b)
		}
	}
	return ctx
}

func remotePromptMode(cj session.CritJSON) string {
	sessionMode := "files"
	if cj.BaseRef != "" {
		sessionMode = "git"
	}
	mode := prompt.PromptMode(cj.ReviewType, sessionMode)
	if mode == "diff" && cj.Story != nil {
		return "story"
	}
	return mode
}

func filesOf(entries []comment.ListedComment) []string {
	seen := make(map[string]bool)
	var out []string
	for _, e := range entries {
		if e.Path == nil || seen[*e.Path] {
			continue
		}
		seen[*e.Path] = true
		out = append(out, *e.Path)
	}
	return out
}

// pulledSummary is the body of the pulled response with crit-web id webID.
func pulledSummary(cj session.CritJSON, webID string) string {
	for _, r := range cj.Responses {
		if r.ExternalID == webID {
			return r.Body
		}
	}
	return ""
}

// shareWaitCommand is `crit share --wait` for the same files and review,
// the command that starts the next remote round.
func shareWaitCommand(files []string, sessionID, outputDir string) string {
	parts := []string{"crit", "share", "--wait"}
	if sessionID != "" {
		parts = append(parts, "--session", clicmd.ShellQuoteArg(sessionID))
	}
	if outputDir != "" {
		parts = append(parts, "--output", clicmd.ShellQuoteArg(outputDir))
	}
	for _, f := range files {
		parts = append(parts, clicmd.ShellQuoteArg(f))
	}
	return strings.Join(parts, " ")
}
