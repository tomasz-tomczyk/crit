package session

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/browser"
	"github.com/tomasz-tomczyk/crit/internal/clicmd"
	"github.com/tomasz-tomczyk/crit/internal/config"
	"github.com/tomasz-tomczyk/crit/internal/daemon"
	"github.com/tomasz-tomczyk/crit/internal/migrate"
	"github.com/tomasz-tomczyk/crit/internal/vcs"
	"golang.org/x/term"
)

var (
	startDaemonForReview     = daemon.StartDaemon
	runReviewClientForReview = daemon.RunReviewClient
)

//nolint:gocyclo // CLI review dispatcher
func RunReview(args []string) error {
	go backgroundCleanup()

	if ResolveServerConfigFn == nil {
		return errors.New("ResolveServerConfigFn not wired")
	}
	sc, err := ResolveServerConfigFn(args)
	if err != nil {
		return err
	}
	if sc == nil {
		return nil // --version
	}
	maybeMigrateHint(sc.Quiet)

	cwd, _ := daemon.ResolvedCWD()

	var key string
	var entry daemon.SessionEntry
	var alive bool
	weStartedDaemon := false

	if sc.SessionID != "" {
		if !daemon.ValidSessionKey(sc.SessionID) {
			return daemon.InvalidSessionIDError(sc.SessionID)
		}
		key = sc.SessionID
		staleEntry, _ := daemon.ReadSessionFile(key)
		entry, alive = daemon.FindAliveSession(key)
		if alive {
			if !sc.Quiet {
				fmt.Fprintf(os.Stderr, "Connected to crit daemon at %s (session %s)\n", entry.BaseURL(), key)
			}
			if !sc.NoOpen && !daemon.DaemonHasBrowser(entry) {
				go browser.OpenBrowserWithCommand(entry.BaseURL(), sc.OpenCmd)
			}
		} else {
			entry, err = reconnectDeadSession(key, staleEntry, sc.NoOpen, sc.Quiet, sc.Title)
			if err != nil {
				return err
			}
			weStartedDaemon = true
		}
	} else {
		branch := ""
		v := vcs.DetectVCS(sc.VCSOverride)
		if v != nil {
			branch = v.CurrentBranch()
		}
		key = daemon.SessionKey(cwd, branch, FocusKeyArgs(sc))

		entry, alive = daemon.FindAliveSession(key)
		if alive {
			if !sc.Quiet {
				fmt.Fprintf(os.Stderr, "Connected to crit daemon at %s (session %s)\n", entry.BaseURL(), key)
			}
			if !sc.NoOpen && !daemon.DaemonHasBrowser(entry) {
				go browser.OpenBrowserWithCommand(entry.BaseURL(), sc.OpenCmd)
			}
		} else {
			if len(sc.Files) == 0 && sc.Focus == nil && sc.PlanDir == "" && PreflightCheckFn != nil {
				if msg := PreflightCheckFn(sc); msg != "" {
					fmt.Fprint(os.Stderr, msg)
					return clicmd.ExitError{Code: 1, Err: errors.New("exit")}
				}
			}
			entry, err = startDaemonForReview(key, args)
			if err != nil {
				return err
			}
			if !sc.Quiet {
				fmt.Fprintf(os.Stderr, "Started crit daemon at %s (session %s, PID %d)\n", entry.BaseURL(), key, entry.PID)
				if dirs := dirArgs(sc.Files); len(dirs) > 0 {
					fmt.Fprintf(os.Stderr, "\nNote: scanning %s — file paths are intended for reviewing a small set of\n"+
						"documents or plans. To review code changes, run `crit` with no arguments\n"+
						"on a feature branch.\n\n", strings.Join(dirs, ", "))
				}
				if !sc.NoIntegrationCheck {
					HintMissingIntegrations()
					if v != nil && v.Name() == "git" && len(sc.Files) == 0 && sc.PlanDir == "" {
						HintSlowGitStatus()
					}
				}
			}
			weStartedDaemon = true
		}
	}

	if weStartedDaemon {
		installDaemonSignalHandler(entry)
	}

	approved := runReviewClientForReview(entry, key, sc.Quiet)
	stopDaemonOnApproval(approved, entry, key, config.LoadProjectConfig(cwd).CleanupOnApproveEnabled())
	return nil
}

// maybeMigrateHint nudges a person on a legacy ~/.crit install towards
// crit migrate-xdg. Only when stderr is a terminal: agents run crit without
// one and never see it. Transitional, like the migrate package.
func maybeMigrateHint(quiet bool) {
	if quiet || !term.IsTerminal(int(os.Stderr.Fd())) {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	migrate.MaybeHint(os.Stderr, home, time.Now())
}
