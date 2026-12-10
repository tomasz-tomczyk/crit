# Scripts

## e2e-share.sh

End-to-end integration tests for the crit CLI to crit-web share flow. Tests the full round-trip: sharing reviews, fetching web comments, re-sharing without duplicates, and unpublishing.

### Prerequisites

- A local crit-web checkout as a sibling directory (`../crit-web` relative to the crit repo root, or set `CRIT_WEB_DIR`)
- PostgreSQL running locally (`mise run db:start` in the crit-web checkout)
- mise (for Go and Elixir toolchain management)

### Usage

```bash
# Self-hosted run, then a hosted run (both modes)
make e2e-share
# With the compatibility tests (older crit-web and older crit CLI)
CRIT_OLD_WEB_DIR=<older crit-web checkout> CRIT_OLD_BINARY=<older crit> make e2e-share

# One mode directly: build crit, start crit-web on :4001, run tests, tear down
./scripts/e2e-share.sh                 # self-hosted crit-web (SELFHOSTED=true)
./scripts/e2e-share.sh --hosted        # hosted crit-web (no SELFHOSTED)
./scripts/e2e-share.sh --old-web <dir> # also start an older crit-web from <dir> on CRIT_WEB_PORT+1

# Start crit-web for manual testing (Ctrl+C to stop); works with --hosted and --old-web
./scripts/e2e-share.sh --serve

# Run tests against an already-running crit-web
./scripts/e2e-share.sh --skip-web

# Run a specific test
./scripts/e2e-share.sh -run TestShareSyncFullLifecycle
./scripts/e2e-share.sh -run TestShareSyncResponses
```

The script starts crit-web commands as `mise exec -- env DB_NAME=… PORT=… mix …`: mise's own `[env]` wins over exported variables, so an exported `DB_NAME` alone would reach `crit_dev`.

### Environment variables

| Variable | Default | Description |
|---|---|---|
| `CRIT_WEB_DIR` | `../crit-web` | crit-web checkout to test |
| `CRIT_WEB_PORT` | `4001` | Port for the test crit-web instance |
| `DB_NAME` | `crit_e2e_<crit-web branch>` | Database of the test crit-web; dropped and set up at each run. Per branch, so worktrees can run at once |
| `CRIT_OLD_WEB_DIR` | unset | Older crit-web checkout; same as `--old-web <dir>`, and what `make e2e-share` passes |
| `CRIT_OLD_WEB_PORT` | `CRIT_WEB_PORT + 1` | Port for the older crit-web |
| `CRIT_OLD_WEB_DB_NAME` | `crit_e2e_oldweb_<its branch>` | Database of the older crit-web |
| `CRIT_OLD_BINARY` | unset | A crit binary built before responses existed (for example from `main` before they shipped) |

The tests read `CRIT_WEB_URL`, `CRIT_WEB_MODE` (`selfhosted` or `hosted`), `CRIT_OLD_WEB_URL`, `CRIT_OLD_BINARY` and `CRIT_BINARY`, which the script sets. A test that needs `CRIT_OLD_WEB_URL` or `CRIT_OLD_BINARY` skips with a message when it is unset; a test for one mode skips in the other.

### What the script does

1. Builds crit via `make build`
2. Drops and sets up the test database (and the older crit-web's, with `--old-web`)
3. Starts crit-web with `E2E=true` on the test port: with `SELFHOSTED=true` (no OAuth), or without it for `--hosted`
4. Waits for `GET /health` to return 200
5. Runs all `TestShareSync*` integration tests with `CRIT_AUTH_TOKEN=""` to bypass any local auth config
6. Tears down crit-web on exit

### Test file: `share_integration_test.go`

Build tag: `//go:build integration` — these tests are excluded from `go test ./...` and only run via `go test -tags integration`.

Tests use `--output <dir>` to write `.crit.json` to a temp directory (not `~/.crit/reviews/`), and `--share-url` to point at the local crit-web instance.

Every test logs its review URL (`t.Logf("  -> Review: ...")`) so you can open them in a browser for visual inspection. Reviews persist on crit-web after tests run (except the unpublish test).

#### Test cases

| Test | What it covers |
|---|---|
| `TestShareSyncIntegration` | Original: share, seed web comment, re-share, verify content + export |
| `TestShareSyncNoComments` | Share with zero comments, verify document on web |
| `TestShareSyncLineComments` | Line-scoped comments: body, position, scope verified on web |
| `TestShareSyncFileComment` | File-scoped comment: body, scope, file_path verified on web |
| `TestShareSyncReviewLevelComments` | Review-level comments shared (tests #297 fix for CLI path) |
| `TestShareSyncMixedCommentTypes` | All 3 scopes together, each verified on web |
| `TestShareSyncResolvedExcluded` | Resolved comments filtered out of share payload |
| `TestShareSyncReshareNoDuplicates` | Re-share preserves comments without duplication |
| `TestShareSyncReshareNoChanges` | No-op when content unchanged (round stays same) |
| `TestShareSyncFetchWebComments` | Web-authored comments pulled into local .crit.json |
| `TestShareSyncFetchWebCommentsNoDuplicates` | Repeated syncs don't duplicate web comments |
| `TestShareSyncMultipleFiles` | Multi-file share with per-file comment association |
| `TestShareSyncMultipleRounds` | Round progression across 3 share cycles, content verified |
| `TestShareSyncCommentWithReplies` | Threaded replies included in share |
| `TestShareSyncUnpublish` | Full unpublish: web deletion + local state cleared |
| `TestShareSyncExport` | Export endpoint returns .crit.json-compatible shape |
| `TestShareSyncFetchReviewLevelWebComment` | Review-level web comments merged into local ReviewComments |
| `TestShareSyncFullLifecycle` | Complete round-trip: local comments with threads, share, web comments added, fetch, re-share (preserved), fetch again (no duplicates) |

Response sync and remote finish (`responses_integration_test.go`). Each runs crit in its own temp `HOME` and checks the local review file and crit-web (`/responses`, `/status`, `/comments`):

| Test | What it covers |
|---|---|
| `TestShareSyncResponses_ServiceAccountShare` | A service account shares with its `crit_sa_` token: comments show as `<name>[bot]`, `author_type` `service_account`; an expired, revoked or malformed `crit_sa_` token is a 401 and `crit share` fails (both modes) |
| `TestShareSyncResponses_LocalFinishStates` | Finish through the daemon's `/api/finish` as commented, approved, approved with comments ("make these last changes, then you're done") and changes_requested: review file response, stdout prompt, upload by `crit share` |
| `TestShareSyncResponses_LegacyReviewFileWithoutResponses` | A review file without `responses` shares and fetches; responses stay empty |
| `TestShareSyncResponses_ShareUploadsResponsesOnce` | A signed-in share uploads local responses; re-shares and fetch don't duplicate them |
| `TestShareSyncResponses_AnonymousShareDropsResponses` | An anonymous share stores no responses; files and comments still go |
| `TestShareSyncResponses_HostedBadUserTokenSharesAnonymously` | Hosted only: a bad user token falls back to an anonymous share (unlike a `crit_sa_` token) |
| `TestShareSyncResponses_FetchWebResponses` | `crit fetch` pulls a reviewer's response and comments (origin `web`, comment ids mapped); repeated fetch and re-share don't duplicate; the re-share keeps the reviewer's comments, author and response link |
| `TestShareSyncResponses_FetchWaitEndsOnWebResponse` | `crit fetch --wait` ends on a reviewer's response and prints the same prompt as a local Finish |
| `TestShareSyncResponses_FetchWaitIgnoresOwnResponse` | The sharer's own response doesn't end `--wait` |
| `TestShareSyncResponses_FetchWaitUntilApproved` | `--until approved` ignores `commented` |
| `TestShareSyncResponses_FetchWaitTimeout` | `--timeout` exits 1 with no change to the review |
| `TestShareSyncResponses_ShareWait` | `crit share --wait` end to end (URL on stderr, prompt on stdout) |
| `TestShareSyncResponses_DaemonWaitEndsOnWebResponse` | A client waiting on a shared review's daemon ends on a crit-web response |
| `TestShareSyncResponses_NewCLIOldWeb` | Needs `--old-web`: share and fetch skip `/responses` silently; `--wait` fails at once with the upgrade message |
| `TestShareSyncResponses_OldCLINewWeb` | Needs `CRIT_OLD_BINARY`: the old CLI shares and re-shares; stored responses are kept and no drafts appear; the new CLI then pulls the response. Skips the comment-kept check: the old CLI sends no `web_id` |
| `TestShareSyncResponses_ProxyAuthBlocksFetchWait` | `proxy_auth: true` blocks `crit fetch --wait` and `crit share --wait` before any request |

#### Adding new tests

- Name test functions `TestShareSync*` so they're picked up by the `-run TestShareSync` filter
- For response and remote-finish scenarios, start from `newResponsesEnv(t)` (temp HOME, `--output` dir, unpublish in cleanup) and `e.startShareDaemon()` (a review daemon, ready when `/api/session` answers)
- Use the helpers: `critShareCmd`, `critUnpublishCmd`, `writeTestCritJSON`, `readCritJSON`, `commentsFromAPI`, `documentFromAPI`, `seedComment`, `seedCommentAt`, `seedReviewComment`, `logReview`, `extractToken`
- Always call `logReview(t, output)` after sharing so the URL is visible in test output
- Use `writeTestCritJSON` (not `writeCritJSON` — that name conflicts with `github.go`)

## e2e-roundtrip.sh and e2e-gitlab-roundtrip.sh

These are the provider-specific runners for one live roundtrip suite in `internal/session`. GitHub uses the `e2e_github` tag, `CRIT_ROUNDTRIP_REPO`, and authenticated `gh`; GitLab uses the `e2e_gitlab` tag, `CRIT_GITLAB_ROUNDTRIP_PROJECT`, and authenticated `glab` (plus optional `CRIT_GITLAB_ROUNDTRIP_HOST` for self-managed instances). Both create and clean up a temporary change request and branch. See `test/roundtrip/README.md` for shared setup and authoring guidance.
