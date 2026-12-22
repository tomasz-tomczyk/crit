# Crit — Development Guide

Single-binary Go CLI that opens a browser-based UI for reviewing code changes and markdown files with GitHub PR-style inline commenting. Multi-file review with git diff rendering and structured review file output for AI coding agents.

## Project map

```
crit/
├── cmd/crit/            # package main — thin CLI (main.go, cli_*.go, wire.go)
├── internal/            # Core logic packages (daemon, server, session, github, share, vcs, …)
├── web/                 # Embedded frontend assets (Go package webassets; embed.go)
│   ├── index.html       # HTML shell — code-review OR live-mode script fork
│   ├── app.js           # Code-review mode JS
│   ├── live-mode*.js    # Live-mode modules
│   ├── crit-agent.js / agent-*.js / agent-marker.css  # Injected iframe scripts
│   ├── crit-*.js        # Shared renderer, SSE, draft, comment UI modules
│   ├── style.css / style-live.css / theme.css
│   ├── __tests__/       # Node.js unit tests (node --test)
│   ├── pierre/          # Vendored @pierre/diffs + Shiki (split ESM, gzip; scripts/build-pierre.mjs)
│   ├── fonts/excalidraw/ # Excalidraw's fonts for the excalidraw renderer (SHA256SUMS, LICENSES.txt)
│   └── *.min.js         # Vendored markdown-it, DOMPurify, mermaid, rough.js, perfect-freehand + laser-pointer, diff-match-patch
├── integrations/        # Drop-in config files for AI coding tools (claude-code, cursor, aider, …)
├── test/                # Test harnesses, E2E, roundtrip docs, shared fixtures
├── Makefile
├── package.json
└── copy-deps.js         # Copies npm deps into web/ for embedding
```

## Key architecture decisions

1. **All frontend assets embedded** via Go's `embed.FS` — produces a true single binary
2. **No frontend build step** — vanilla JS, no npm/webpack/framework. npm is only for fetching vendor libs.
3. **Two modes**: "git" mode (auto-detect from git) and "files" mode (explicit file arguments)
4. **markdown-it for parsing** — chosen because it provides `token.map` (source line mappings per block)
5. **Block-level splitting** — lists, code blocks, tables, blockquotes split into per-item/per-line/per-row blocks so each source line is independently commentable
6. **Diff rendering is `@pierre/diffs`** — the review list (git and files mode) is one Pierre `CodeView`: virtualization, sticky headers, Shiki highlighting in a worker pool, word diffs, split/unified, context expansion. Crit supplies the file header, comments/forms as annotations, keyboard focus and jumps. Rendered markdown (Document view) is Crit's line-block document inside a Pierre item. Story chapters use Pierre `FileDiff`. See `docs/frontend-js.md`.
7. **Comments reference source line numbers** — stored in `<state>/reviews/<key>/review.json` (the state folder, `userdirs.StateDir`) with per-file sections
8. **Real-time output** — review file written on every comment change (200ms debounce)
9. **File watching** — files mode polls mtimes; reloads via SSE. Git mode counts the agent's edits only while waiting for the agent: each tick stats the session files, their dirs and the repo root (no git run; not `.git/index`, which read-only `git status` rewrites); `git status --porcelain` is a backstop that runs off the watch loop, only while a browser is connected, waiting 10x its last duration (1s to 5 min) between runs (`internal/session/watch_git.go`)
10. **Localhost by default** — server binds to `127.0.0.1` (no CORS headers needed). Non-loopback `--host` / `CRIT_HOST` / global `host`, or any `public_url`, require `--allow-unauthenticated-network` / `CRIT_ALLOW_UNAUTHENTICATED_NETWORK=1` (Crit has no network auth).
11. **Two-level config** — global config (`~/.config/crit/config.json`, legacy `~/.crit.config.json`; resolved by `internal/userdirs`) merged with `.crit.config.json` (project), CLI flags override both. `agent_cmd`, `auth_token`, `share_url`, and `plan_approve_mode` are global-only (prevents malicious repos from hijacking agent commands, redirecting share requests, or weakening Claude Code permissions)
12. **Headless CLI comment** — `crit comment` writes directly to the review file without starting the server; SSE notifies any running server
13. **Comment threading** — comments support nested replies and a `resolved` boolean. Review file schema nests replies inside each comment's `replies` array.
14. **Centralized review storage** — `<state>/reviews/<key>/` keyed by cwd + branch (git mode) or cwd + args (file mode)
15. **VCS abstraction** — `vcs.go` defines a backend interface; `git_vcs.go`, `sapling.go`, and `jj.go` are the implementations. Auto-detected, overridable via `--vcs` flag or `vcs` config key. Subcommands not yet threaded through (see TODO at `main.go:1826`).
16. **Pluggable renderers** — `web/crit-renderers.js` registry; two registration kinds: `kind: 'fence'` (by info string, `langs`) and `kind: 'file'` (by glob, `paths`, `<label> / Source` toggle, `viewMode: 'rendered'`). Built-in mermaid (`crit-renderer-mermaid.js`) covers ```` ```mermaid ````, `*.mermaid`, `*.mmd`, and injects `mermaid.min.js` only on the first diagram (not in `index.html`); built-in excalidraw (`crit-renderer-excalidraw.js`) covers ```` ```excalidraw ````, `*.excalidraw`, `*.excalidraw.json`, drawing with `rough.min.js` and `freehand.min.js` (freedraw) in Excalidraw's fonts; a lone scene opens in preview mode as a canvas page (`excalidraw-canvas.html` + `crit-excalidraw-canvas.js`, served by `servePreviewExcalidraw`) where the agent's hover box and pins work per element (`#excalidraw-<id>`) (`web/fonts/excalidraw`, copied from the Excalidraw repo; `SHA256SUMS` + `LICENSES.txt` there), all loaded on first use. New renderers ship in `web/` (no external script loading). See `docs/renderers.md`.
17. **Focus mode** — sub-views over the file list: file focus, range focus (`--range A..B`), stacked focus (range layer in a stacked PR). Lives in `focus_*.go` and `/api/focus`.

<important if="you are writing a plan, design doc, or implementation proposal, or about to commit">
Do not commit plan files to the repo — keep them as untracked local files (or in `/tmp`). This includes `*-plan.md`, `*-proposal.md`, and other AI-generated design docs. Repo history should contain implementation, not planning artifacts. Exception: test fixtures under `test/` that a test explicitly reads.
</important>

<important if="you need to build, test, lint, or run crit">

```bash
go build -o crit ./cmd/crit                           # Build
go test ./...                                         # Run all tests
gofmt -l .                                            # Check formatting (should be clean)
golangci-lint run ./...                               # Lint (should be clean)
make build-all                                        # Cross-compile to dist/
./crit                                                # Git mode (auto-detect changed files)
./crit test-plan.md                                   # Review specific file(s)
./crit --no-open --port 3000 test-plan.md             # Headless on fixed port
```
</important>

<important if="you need to know what crit subcommands do or are adding/modifying a CLI subcommand">

Subcommands are dispatched via `commandDispatch` in `main.go`. Anything not in the table falls through to `runReview`.

```
crit                          # Review git changes (starts daemon, blocks for feedback)
crit <file|dir> [...]         # Review specific files or directories (falls through to runReview)
crit review [...]             # Explicit review invocation (same as default)
crit live <url>               # Review a running web app in live mode (also: crit <url>)
crit preview <file.html>      # Review a local HTML file in preview mode (also: crit <file.html>); an Excalidraw scene (crit <file.excalidraw>) previews as a canvas
crit stop [--all]             # Stop daemon for current directory; --all stops every daemon
crit status [--json]          # Show review file path, daemon status, comment stats
crit resume [--list | <id>]   # Pick a stored review to reopen (interactive list of every state folder's reviews/)
crit cleanup [--days N] [--force]  # Delete stale review files from every state folder's reviews/
crit migrate-xdg [--dry-run]       # Move ~/.crit.config.json and ~/.crit/ to the XDG folders (transitional)
crit pull [pr-number]         # Fetch GitHub PR comments into the review file
crit push [--dry-run] [--event <type>] [-m <msg>] [--commit <sha>] [pr]  # Post review comments as a GitHub PR review
crit pr [num|url]             # Thin shim — forwards to `crit review --pr <n>`; no arg = PR for current branch
crit fetch [--wait [--timeout <dur>] [--until <states>]]  # Pull crit-web comments and responses; --wait blocks for a crit-web response and prints the finish prompt (no finish hooks run)
crit comment <path>:<line[-end]> <body>         # Add a comment (no server needed)
crit comment --selector <css> [--route <path>] <body>  # Pin a DOM element (live or HTML preview)
crit comment --reply-to <id> [--resolve] <body> # Reply to a comment
crit comment --json [--file <path>] [--author <name>]  # Bulk add comments from JSON (stdin or --file; - = stdin)
crit share [--wait ...] <file> [file...]  # Share files to crit-web, print URL; --wait then waits like `crit fetch --wait`
crit unpublish                # Remove shared review from crit-web
crit config [--generate]      # Print resolved config (or starter template)
crit install <agent>          # Install integration config for an AI tool
crit auth ...                 # Auth flow for hosted crit-web (login/logout)
crit plan [...]               # Plan-file workflow
crit plan-hook [--mode claude|codex]  # Internal hook used by agent plan flows
crit check                    # Self-check (env, git, gh availability)
crit _serve                   # Internal: foreground server (used by daemon spawn)
crit --version | -v           # Version
crit help | --help | -h       # Show help
```
</important>

<important if="you are working with config files (the global config or .crit.config.json) or adding a config key">

Two-level JSON config files, merged (project overrides global):

User-level paths (global config, `prompts/`, `hooks/`, `custom.css`, and the state root holding `sessions/`, `reviews/`, `plans/`, `plan-sessions.json`, `stats.json`, `exports/`) are resolved only through `internal/userdirs`: XDG location if it exists, else the legacy `~/.crit.config.json` / `~/.crit/` one if it exists, else legacy on an existing install and XDG (`$XDG_CONFIG_HOME/crit`, `$XDG_STATE_HOME/crit`) on a fresh one. Never join `".crit"` onto the home directory directly. `testutil.SetHome` seeds `~/.crit` so tests see the legacy layout; use `testutil.SetFreshHome` for XDG cases.

- **Global**: `~/.config/crit/config.json` (legacy `~/.crit.config.json`) — user-wide defaults
- **Project**: `.crit.config.json` in repo root — per-project overrides

Config keys: `port`, `host`, `no_open`, `share_url`, `quiet`, `output`, `author`, `base_branch`, `ignore_patterns`, `auto_viewed_patterns`, `default_markdown_view`, `agent_cmd`, `auth_token`, `auth_user_name`, `auth_user_email`, `auth_user_id`, `plan_approve_mode`, `cleanup_on_approve`, `notify_on_round_ready`, `disable_stats`, `no_update_check`, `no_integration_check`, `vcs`, `proxy_auth`, `live_cookie`, `live_cookie_file`, `live_cdp_url`, `close_on_approve_after_ms`, `stale_review_days`, `remote_images`, `languages`.

- `port` is a number or a `"first-last"` range string (also accepted by `--port` and `CRIT_PORT`); with a range the daemon binds the first free port, and live mode binds the first free pair N, N+1 inside the range
- `base_branch` overrides auto-detected default branch (used as diff base in git mode, and by `crit pull`/`crit push`/`crit comment`)
- `author` falls back to the configured VCS user name if not set
- `agent_cmd`, `auth_token`, `share_url`, `proxy_auth`, `plan_approve_mode`, `close_on_approve_after_ms`, `stale_review_days`, and `remote_images` are **global config only**; project-level config cannot override (security — prevents malicious repos from hijacking the agent command, redirecting share requests to an attacker-controlled host, weakening Claude Code permissions, or forcing a reviewer's tab to auto-close, or shortening review retention for every project, or making the reviewer's browser fetch agent-chosen URLs)
- `close_on_approve_after_ms` (default: unset/disabled) — auto-close the review tab N ms after Approve, with or without open comments; negative values are treated as unset. Not included in `crit config --generate` scaffolding.
- `proxy_auth` (default: `false`) — when `true`, terminal `crit share` / `crit fetch` / `crit unpublish` are blocked (SSO proxy); the browser UI uses a popup relay instead. Global-only for security. See proxy-auth transport rules.
- `cleanup_on_approve` (default: `true`) — auto-delete review file when reviewer approves, with or without open comments
- `stale_review_days` (default: `14`) — age in days after which the background sweep started by `crit review` / `crit plan` deletes an untouched review; unset or non-positive values use the default. Not included in `crit config --generate` scaffolding.
- `notify_on_round_ready` (default: `false`) — opt in to a desktop notification when a review round becomes ready for the human. On macOS, install `terminal-notifier` so the notification's click action opens the review URL; without it, clicking falls back to AppleScript `display notification`, which macOS attributes to Script Editor instead of the browser
- `remote_images` (default: `[]`) — hosts whose http(s) images and media the review page loads without a click (`"img.shields.io"`, `"*.example.com"` = subdomains only, `"*"` = any). Goes into the page CSP (`img-src`/`media-src`, `internal/server/csp.go`) and into index.html's `crit-remote-images` meta tag for `web/crit-remote-images.js`. Invalid entries are dropped with a stderr warning; a project-level value is ignored with a warning.
- `disable_stats` (default: `false`) — disable session stats recording to `<state>/stats.json`
- `ignore_patterns` are unioned (global + project both apply); types: `*.ext`, `dir/`, `exact.file`, `path/*.ext`
- `auto_viewed_patterns` are unioned (global + project both apply); matched client-side against file paths and applied once per launch to auto-mark matching files viewed (collapsed). No runtime default (empty). Plumbed through `/api/config` only — Go does no glob matching.
- `default_markdown_view` (`"diff"` | `"document"`, default unset = diff in git mode) — initial view for markdown files (Document/Diff toggle) in git mode. Project **overrides** global (scalar, not unioned). Invalid values are ignored with a stderr warning. No CLI flag. Plumbed through `/api/config` only.
- `languages` (object, default `{}`) — file pattern → review language: `"markdown"` (or `"md"`) sets `file_type: "markdown"`, `"text"` (or `plaintext`/`txt`/`plain`) turns highlighting off, `"auto"` keeps detection (lets a project undo a global rule), anything else is a Shiki grammar name sent to the frontend as the file's `lang` (wins over Pierre's detection and `LANGUAGE_OVERRIDES`). Unioned, project wins per pattern. Patterns match case-insensitively; the most specific match wins (an exact name or directory over any glob, then the longest pattern). Compiled in `ResolveDaemonCLIConfig` against `web/pierre/languages.json` (written by `scripts/build-pierre.mjs`): an unknown name is a startup error. Applied by `Session.SetLanguages` before the session is served; every `detectFileType` call takes the rules. Applies to git and files modes only (live/preview sessions return before `SetLanguages`, though the config is still validated). Patterns match repo-relative paths; a malformed glob is a startup error.
- `vcs` selects backend: `"git"` (default), `"sl"` (sapling), or `"jj"` (Jujutsu)
- `auth_*` keys hold cached hosted-crit-web credentials (set by `crit auth`); treat as secrets
- `live_cookie` / `live_cookie_file` forward session cookies to the upstream app in live mode (global or project; prefer gitignored `live_cookie_file` e.g. `.crit/live-cookies.txt`). CLI: `crit live --cookie`, `--cookie-file`
- `live_cdp_url` reuses cookies from a local Chrome DevTools endpoint (global or project). CLI: `crit live --cdp-url`. Explicit `--cookie` values override CDP cookies with the same name.
- CLI flags override config file values
</important>

<important if="you are adding or modifying a CLI subcommand that HTTP-calls crit-web (share, fetch, unpublish, or any new crit-web API interaction)">

Self-hosted crit-web behind an SSO reverse proxy cannot be reached from the terminal. When `proxy_auth: true` in global config:

1. **Terminal subcommands** must call `checkProxyAuthCLIAllowed("crit <cmd>")` at the top of the `Run*` entrypoint (`internal/share/cli.go` pattern). Fail fast with the shared message — do not HTTP-call crit-web and get an HTML login page.
2. **Browser UI** must implement both transports: direct Go HTTP when `proxy_auth` is false; popup relay via `web/crit-share.js` + crit-web `assets/js/share_receiver/handlers.js` when true. See `.claude/rules/proxy-auth-transport.md`.
3. **New crit-web endpoints**: add a popup handler in crit-web `share_receiver/handlers.js` (same-origin fetch proxy to the existing `/api/...` endpoint — no relay-specific API). Add the relay branch in `web/crit-share.js` / `web/app.js`.
4. **Integration tests** that exec the `crit` binary must use an isolated temp `HOME` (`runCritCmd` in `share_integration_test.go`) so a developer's `proxy_auth` setting doesn't skew results.

Full rules: `.cursor/rules/proxy-auth-transport.mdc` / `.claude/rules/proxy-auth-transport.md`.
</important>

<important if="you are working with crit pull, crit push, or GitHub PR sync">

Requires `gh` CLI installed and authenticated.

- `crit pull` fetches PR review comments (RIGHT-side only) and merges them into the review file, deduplicating by author+lines+body
- `crit push` reads the review file and posts unresolved comments as a GitHub PR review
- `crit push --dry-run` shows what would be posted without creating the review
- `crit push --event approve` submits an approval; `--event request-changes` requests changes (default: `comment`)
- `crit push -m 'message'` adds a review-level body message
- `crit push --commit <sha>` pins the review to the commit that was reviewed; accepts anything `git rev-parse` resolves. In CI pass the PR/MR head SHA (`${{ github.event.pull_request.head.sha }}`; GitLab `$CI_MERGE_REQUEST_SOURCE_BRANCH_SHA` in merged results pipelines, `$CI_COMMIT_SHA` otherwise): in a GitHub `pull_request` run `HEAD` / `$GITHUB_SHA` is a merge commit outside the PR. GitHub: the pin must be one of the PR's commits (checked up front), and the review, approval included, is recorded on it via `commit_id`. GitLab: notes are positioned on that MR version, and `--event approve` is refused unless the pin is still the MR head
- PR number auto-detected from current branch, or pass explicitly: `crit pull 42`
- Any code path that imports comments from an external source (GitHub PR, crit-web) into the local review file MUST dedup against local state first: `buildLocalIDSet` + `buildLocalFingerprintIndex` + `dropDuplicateWebComment`. This applies to direct HTTP paths AND browser relay paths. Calling `mergeWebComments` without pre-filtering causes duplicate comments on repeated pull.
</important>

<important if="you are writing, running, or modifying Playwright E2E tests in test/e2e/">

The `test/e2e/` directory contains Playwright tests against a real compiled `crit` binary — no mocking.

### Running

```bash
make e2e                                              # Full suite
cd test/e2e && npx playwright test tests/comments.spec.ts  # One file
cd test/e2e && npx playwright test --headed                # Visible browser
E2E_DEBUG=1 make e2e                                  # Enable video + trace capture on failure
make e2e-report                                       # View HTML report with screenshots
```

### Projects

Eleven Playwright projects. Test naming convention determines which project runs which file:

| Project | Port | Fixture | Test glob |
| --- | --- | --- | --- |
| `git-mode` | 3123 | `setup-fixtures.sh` (git repo + feature branch) | `*.spec.ts` (excludes other suffixes) |
| `mobile` | 3123 (3131 under `run.sh`) | `setup-fixtures.sh` (reuses a git-mode fixture) at 375x812, `hasTouch: true` | `*.mobile.spec.ts` |
| `file-mode` | 3124 | `setup-fixtures-filemode.sh` (plain files, no git) | `*.filemode.spec.ts` |
| `single-file-mode` | 3125 | `setup-fixtures-singlefile.sh` (one markdown file) | `*.singlefile.spec.ts` |
| `multi-file-mode` | 3127 | `setup-fixtures-multifile.sh` (code + markdown files) | `*.multifile.spec.ts` |
| `range-mode` | 3128 | `setup-fixtures-range-mode.sh` (`--range A..B` stacked git) | `*.rangemode.spec.ts` |
| `live-mode` | 3129 | `setup-fixtures-livemode.sh` (Go upstream + crit live) | `*.livemode.spec.ts` |
| `preview-mode` | 3126 | `setup-fixtures-preview.sh` (a lone Excalidraw scene, opened as a canvas) | `*.previewmode.spec.ts` |
| `share-transport` | 3132 (stub crit-web on 3133) | `setup-fixtures-sharetransport.sh` (file mode + stub crit-web) | `*.sharetransport.spec.ts` |
| `perf` | 3134 | `setup-fixtures-perf.sh` (300 files + large markdown) | `*.perf.spec.ts` |
| `huge` | 3136 | `setup-fixtures-huge.sh` (~2,500 files; document taller than 2^22px) | `*.huge.spec.ts` |

The `mobile` project shares a git-mode fixture. `run.sh` runs git-mode as two shards on two fixtures (3123, 3131) and starts mobile on the 3131 fixture only after git shard 2/2 finishes, so the two never race on shared comment state (both `DELETE /api/comments` in `beforeEach`).

`run.sh` starts each project as soon as its own fixture answers `/api/session` (it fails fast if a fixture exits or isn't ready within `E2E_READY_TIMEOUT`, default 300s). Fixture scripts must use the `lib.sh` lifecycle helpers — `e2e_cleanup_install`, `e2e_cleanup_add <tmp dirs>`, `e2e_spawn` for helper servers, `e2e_serve "$CRIT_BIN" _serve …` instead of `exec` — so a SIGTERM from `run.sh`/Playwright stops crit and deletes the temp dirs. `e2e_export_fake_home` also sets `CRIT_NO_INTEGRATION_CHECK=1` and `CRIT_NO_UPDATE_CHECK=1`. Each `run.sh` project writes its screenshots and traces to `test-results/<name>/` (`git-1`, `mobile`, …), and `run.sh` merges their `.last-run.json` files so `make e2e-failed` reruns every failure. Generate fixture files with shell builtins or one `awk`, never a process per file (Git Bash on Windows makes each spawn ~20-50x slower). `perf`, `huge` and `share-transport` fail on CI when a test only passes on retry (`failOnFlakyTests`).

CI runs E2E on PRs via `.github/workflows/test.yml`; a separate `coverage.yml` uploads unit coverage on push to `main`. Failed test artifacts are uploaded.

### Best practices

- **Never `waitForTimeout` / `setTimeout`** for state. Use auto-retrying assertions (`toPass()`, `toHaveClass()`, `toBeVisible()`). Sleep is OK only inside polling loops where you're already retrying.
- **Never `.count()` followed by `expect(count).toBe(N)`** — that's a snapshot. Use `await expect(locator).toHaveCount(N)` or wrap in `toPass()`.
- **Always import shared helpers from `./helpers`** (the file is `test/e2e/tests/helpers.ts`, plus `range-helpers.ts` for range-mode tests): `clearAllComments`, `loadPage`, `mdSection`, `goSection`, `jsSection`, `switchToDocumentView`, `dragBetween`, `clearFocus`, `addComment`, `getMdPath` (and `rangeFixture`, `ensureRangeFocus`, `ensureStackedFocus` from `range-helpers`). Don't redefine locally. Use `Page` types, not `any`.
- **Always call `clearAllComments(request)` in `beforeEach`** — server persists comments across tests. This calls `DELETE /api/comments` (bulk endpoint).
- **Markdown defaults**: git mode → diff view (call `switchToDocumentView()`); file mode → document view (no toggle).
- **Parallel execution**: projects run in parallel via shell. Within a project, tests run sequentially (`workers: 1`) — don't change this; they share server state.
- **Scroll before interact**: in file-mode (multiple files below the fold), call `scrollIntoViewIfNeeded()` before hover/click/drag.
- **CSS selectors**: check existing tests for class names (e.g. `.tree-comment-badge`, not `.tree-file-comments`).
</important>

<important if="you are running or modifying share integration tests (build tag: integration)">

`share_integration_test.go` exercises the crit ↔ crit-web share flow. When modifying share logic, the share payload, comment sync, or any crit-web interaction:

1. Run: `make e2e-share` (self-hosted, then hosted crit-web; or `./scripts/e2e-share.sh [--hosted]`). Set `CRIT_OLD_WEB_DIR` and `CRIT_OLD_BINARY` to also run the old crit-web / old CLI compatibility tests
2. Add new test cases for new share functionality — name them `TestShareSync*`
3. Inspect on web: `./scripts/e2e-share.sh --serve` starts crit-web and logs review URLs

Requires a local crit-web checkout at `../crit-web` and PostgreSQL. See `scripts/AGENTS.md` for full details.
</important>

<important if="you are modifying crit pull, crit push, GitHub PR comment sync, the review-file ↔ GitHub roundtrip, or anything in `github.go` / `pr_cache.go` / `pr_fetch_test.go` / `push_buckets.go` / `comment_cli.go` reply handling">

`roundtrip_integration_test.go` (build tag `e2e_github`) exercises the crit ↔ GitHub PR roundtrip against a real sandbox PR. When modifying pull/push, GitHub-comment-bucket logic, reply posting, or `mergeGHComments*` dedup:

1. Run: `make e2e-roundtrip` (or `./scripts/e2e-roundtrip.sh -run <TestName> -v` for one scenario)
2. Add new `TestRoundtrip_<Name>` scenarios for new state transitions — see `test/roundtrip/README.md` for authoring notes
3. If a scenario is currently `t.Skip`'d against an issue and your change fixes the underlying bug, REMOVE the skip and run the scenario

Requires `gh` authenticated and `CRIT_ROUNDTRIP_REPO=<owner>/crit-roundtrip-sandbox` exported. Each scenario opens-then-closes a real PR (~10-25s each, ~100s suite). Tests are local-only (build tag keeps them out of CI / default `go test ./...`).
</important>

<important if="you are adding or modifying HTTP API endpoints in server.go">

All routes wrapped with `s.withReady` return 503 until session init completes — except `/api/health` and `/api/qr`.

Session-scoped:

- `GET  /api/health` — liveness probe (no readiness gate; used for daemon health checks); `{status, browser_clients, review_clients, api_version}` (`review_clients` = review-cycle requests waiting for a finish) — bump `APIVersion` only for breaking HTTP API changes; missing `api_version` = 0
- `GET  /api/qr` — QR code for current shared URL
- `POST /api/shutdown?pid=<daemon pid>` - graceful stop, same path as SIGTERM; CLI-only (403 on `Sec-Fetch-Site`/`Origin`), 409 when `pid` is another daemon's (checked before readiness, so also during init)
- `GET  /api/session` — session metadata
- `GET  /api/config` — `{share_url, hosted_url, delete_token, version, latest_version, ...}`
- `GET  /api/review-cycle` — review-cycle metadata (round number, edits-since-last)
- `POST /api/share` — perform a share (POST to crit-web `/api/reviews`); returns URL+delete_token
- `POST /api/share-url` / `DELETE /api/share-url` — persist or unpublish shared URL
- `POST /api/finish` — write review file, return prompt for agent. Optional JSON body `{state, body}`: `state` is `commented` | `approved` | `changes_requested`, `body` an optional summary. No state → approved when no comment is unresolved, else commented. Appends a response to the review file's `responses`
- `GET  /api/responses` — the review's responses (finished reviews), oldest first
- `POST /api/responses/merge` — merge crit-web responses the browser pulled through the proxy_auth popup relay (`{responses: [...]}` in crit-web's shape)
- `GET  /api/events` — SSE stream (file-changed, edit-detected, server-shutdown)
- `GET  /api/wait-for-event` — long-poll until finish (used by `crit` daemon mode)
- `POST /api/round-complete` — agent signals all edits done; triggers new round
- `…/api/focus` — set/clear focus (file or range scope)
- `…/api/picker` — file-picker UI backend
- `POST /api/agent/request` — send comment to configured `agent_cmd`
- `GET  /api/branches` — list local branches (for base-branch picker)
- `GET|POST /api/base-branch` — read/update active base branch
- `GET  /api/commits` — list commits between base ref and HEAD (git mode only)
- `GET  /api/files/list` — list session files (lighter than `/api/session`)
- `GET  /api/files/comments` — every file's visible comments keyed by path (`?round=N` in files mode); one request instead of one per file
- `GET|POST /api/comments` — list/add review-level comments
- `PUT|DELETE /api/review-comment/{id}` (and `/replies[/{rid}]`, `/resolve`) — review-comment CRUD

File-scoped (require `?path=X`):

- `GET  /api/file?path=X` — file content + metadata
- `GET  /api/file/diff?path=X` — diff hunks (git diff for code; inter-round diff for markdown)
- `GET|POST /api/file/comments?path=X` — list/add comments (10MB body limit on POST); a line comment with a stale `file_hash` returns 409
- `PUT|DELETE /api/comment/{id}?path=X` — update or delete (10MB body limit on PUT)
- `POST|PUT|DELETE /api/comment/{id}/replies[/{rid}]?path=X` — reply CRUD
- `PUT /api/comment/{id}/resolve?path=X` — set resolved state

Static: `GET /files/<path>` — serve files from repo root (path traversal protected). `GET /custom.css` — the user's `custom.css` (`userdirs.CustomCSS`; 204 when absent or unusable). `GET /` — embedded frontend assets.
</important>

<important if="you are modifying server security, request handling, or path-validation logic">

- Server binds to `127.0.0.1` by default. Non-loopback listen or any `public_url` refuses to start unless `--allow-unauthenticated-network` / `CRIT_ALLOW_UNAUTHENTICATED_NETWORK=1` is set (CLI/env only — never project config). Prefer SSH `-L`, Tailscale Serve to loopback, or Docker `-p 127.0.0.1:port:port`.
- State-changing requests (POST/PUT/PATCH/DELETE) with a `Sec-Fetch-Site` header must be `same-origin`. Missing header is allowed (CLI/curl/agent). `cross-site` is rejected — CSRF defense against malicious pages posting to loopback. Complements `checkHost` (DNS-rebinding); does not authenticate network clients.
- `/files/` validates paths, blocks `..` traversal, verifies resolved path stays within repo root, and sends `Content-Security-Policy: sandbox` (no scripts, opaque origin) + `nosniff`: the review page only loads it as `<img>`, and a repo HTML/SVG opened there directly must not run on the daemon origin
- The live/preview redirect notice ("Open in real browser") opens only http(s) URLs on another origin (`openableURL` in `live-mode.redirect-notice.js`): the URL comes from the untrusted framed page, and the chrome opens it unsandboxed
- Body size: 10MB for comments, 1MB for share-url via `http.MaxBytesReader`
- HTTP server: `ReadTimeout: 15s`, `IdleTimeout: 60s` (no `WriteTimeout` — SSE needs open connections)
- Comment renderer uses `html: true` then DOMPurify with a pinned GitHub-compatible allowlist (`web/comment-html.js`) before `innerHTML` — never trust raw comment HTML
- Review page shells (`/`, `/index.html`, `/live`, `/preview`, `/themes`, `/themes.html`) go through `serveShell` (`internal/server/csp.go`), which sends a Content-Security-Policy: `script-src 'self' 'wasm-unsafe-eval'` plus a hash of each inline `<script>` (computed per response, so editing an inline script needs no hash update; inline event handlers would break), `connect-src 'self'`, `form-action 'self'`, `frame-src 'self' http: https:` (live mode's frame navigates wherever the framed app goes), `frame-ancestors 'self'`, and `img-src`/`media-src` limited to `'self' data: blob:` plus `remote_images`; it also sends `X-DNS-Prefetch-Control: off` so link hostnames aren't resolved on render. The live proxy's pages are outside this policy. `/preview-content` (the previewed HTML and its sibling files) is untrusted and shares the daemon's host:port, so every response there carries its own `Content-Security-Policy: sandbox allow-scripts …` without `allow-same-origin` (`previewContentCSP`, `preview_handlers.go`), and the preview iframe gets the same `sandbox` attribute: the previewed page has an opaque origin, so it cannot read or write `/api/*` or touch the review page, and talks to the chrome by postMessage only (the chrome accepts origin `"null"` from its own iframe's window). Sibling paths refuse hidden files (`.env`, `.git/`) and resolve symlinks before the containment check. Code in that frame cannot use cookies or Web Storage (the Excalidraw canvas gets its theme from the server and carries its view in `window.name`), and its CORS loads from the daemon need `Access-Control-Allow-Origin: *` (agent scripts, `agent-marker.css`, `/fonts/`). `security.previewmode.spec.ts` covers this. Rendered HTML must pass `window.crit.remoteImages.rewriteHtml` before `innerHTML` so blocked remote images show a click-to-load placeholder instead of a CSP-blocked broken image; a click loads the image in a sandboxed iframe from `GET /remote-image?src=` (its own strict CSP). Never add an outside origin to `connect-src` or `img-src`: content on this page may be written by an agent, and any request it can trigger is a way to send data out
- Document renderer uses `html: true` so raw HTML in Markdown still renders, but `web/document-html.js` runs html_block tokens and inline runs with html_inline through DOMPurify (default profile, no `<style>`/`<form>`/`style=`). Word-diff HTML is spliced in as a string after that, so `app.js` cleans it again with `sanitizeRendered` (keeps crit's own inline styles). A reviewed file is untrusted: it must not run script in the daemon origin
</important>

<important if="you are modifying web/ — app.js, style.css, theme.css, or index.html">

Frontend split: `index.html` (HTML shell), `app.js` (all logic), `style.css` (layout/components), `theme.css` (theme variables).

User stylesheet: `custom.css` in the global config folder (`config.CustomCSSPath()`) is served at `GET /custom.css` and linked as `<link id="critCustomCSS">`, which must stay the last stylesheet in `index.html` and `themes.html` (the live bootstrap inserts `style-live.css` before it). The Settings "Custom CSS" card reads `custom_css_path` / `custom_css_exists` from `/api/config`; the "Use custom CSS" switch (`customCSS` setting) disables the link via `crit-theme-palette.js`. `data-crit-mode` (`light` | `dark`) on `<html>` is for user stylesheets, so keep it and the `--crit-*` variables stable.

### Multi-file state model

Three top-level globals in `app.js`: `session` (mode, branch, base_ref, review_round, files), `files` (per-file render state with comments, lineBlocks), `activeForms` (multiple comment forms can be open simultaneously). See top of `app.js` for shapes.

### Source line mapping (markdown)

1. Parse with `markdown-it` to get tokens with `token.map` (source line ranges)
2. `buildLineBlocks()` dispatches to per-token-type handlers: `handleFenceToken`, `handleListToken`, `handleTableToken`, `handleBlockquoteToken`
3. Container tokens (lists, tables, blockquotes) are drilled into — each item/row/child becomes its own block
4. Code blocks (`fence` tokens) split into per-line blocks, highlighted by Shiki (`crit-code-highlight.js`; grammars tokenized in Pierre's worker pool while the file loads)
5. Each block gets a gutter entry with its source line number(s)
6. Comments are keyed by `end_line` and displayed after their referenced block

### Diff rendering (code files)

`@pierre/diffs` renders every diff and code file (`web/crit-pierre-view.js` wraps CodeView, `web/crit-pierre-adapter.js` maps Crit's model). Pierre's DOM lives in open shadow roots: lines are `[data-line]`, gutters `[data-column-number]`, the hover `+` is `[data-utility-button]`. Crit content (header, comment cards, forms, rendered documents) is light-DOM annotations. Don't reach into the shadow DOM except through the existing helpers (selection, quote highlights, line tints).

### Known complexities

- `markdown-it` token.map quirks: last list item often claims a trailing blank line — code trims trailing blank lines from item ranges.
- Table separators (`|---|---|`): not in tokens, appear as gap lines. Detected via regex and hidden with CSS.
- Table rows remain separate source blocks for comments. Document view groups
  them into one native auto-layout `<table>`; rendered diff paths retain
  standalone row HTML as a compatibility fallback.
- CodeView virtualizes the file list: an off-screen file has no DOM. Navigate through `pierreView.scrollToFile/scrollToLine` (or the tree) rather than assuming a file's elements exist. Only a mounted rendered document keeps the classic `#file-section-<path>` wrapper.
- E2E: act on Pierre lines through the helpers (`hoverLine`, `openLineComment`, `revealFile`); they scroll the line into view and settle first.
</important>

<important if="you are changing any agent-*.js, crit-agent.js, or agent-marker.css in web/">

These files are the scripts crit injects into live/preview iframes — the canonical set + order is `agentScriptFiles` in `server.go`, plus `agent-marker.css` (served at `/agent-marker.css`). **crit-web vendors them verbatim** into `crit-web/priv/static/preview-agent/` so DOM anchoring stays byte-identical across both renderers.

When you change any of these files here:

1. Re-sync into crit-web: run `crit-web/scripts/sync-preview-agent.sh` (copies the 8 files from `../crit/web/`).
2. Commit the change in **both** repos.

crit-web's drift-guard test `test/crit_web/preview_agent_sync_test.exs` fails loudly if the vendored copies diverge (and skips when the sibling `crit/` checkout is absent, e.g. CI). Don't hand-edit `crit-web/priv/static/preview-agent/*` — always re-sync from here.
</important>

<important if="you are adding CSS variables or modifying theme.css">

Header has a 3-button theme pill (System / Light / Dark):

- No `data-theme` attribute → system preference via `prefers-color-scheme`
- `data-theme="light"` / `data-theme="dark"` → explicit override
- CSS vars are set in `:root` (dark fallback), `@media (prefers-color-scheme: light) html:not([data-theme])`, `[data-theme="dark"]`, and `[data-theme="light"]` blocks. **Define every new variable in all four blocks.**
- Theme choice persisted via `crit-settings` cookie (`theme` key, `"system"` | `"light"` | `"dark"`).
- Use CSS custom properties from `theme.css` for all colors. Never hardcode hex values.
</important>

<important if="you are modifying share, unpublish, or share-button UI in crit/">

Sharing is opt-in. When `--share-url` (or `CRIT_SHARE_URL` env var, or `share_url` in config file) is set:

- Share button appears in the header
- Click POSTs document + comments to `{share_url}/api/reviews` (crit-web API)
- Response `{url, delete_token}` persisted to review file via `POST /api/share-url`
- Share-notice banner shows the URL with Copy / Unpublish actions
- Unpublish calls `DELETE {share_url}/api/reviews?delete_token=...` then clears local state
</important>

<important if="you are modifying multi-round logic, round-complete, or finish handling">

When the agent runs `crit` again (or calls `POST /api/round-complete`):

- **Markdown files**: snapshot content, carry forward unresolved comments, re-read from disk
- **Code files**: re-run git diff against base ref to get updated hunks
- **File list**: re-run `ChangedFiles()` to detect new/removed files
- Waiting modal shows live count of file edits while the agent works
- Diff toggle for markdown shows inter-round changes
</important>

<important if="you are modifying daemon spawning, session lookup, or <state>/sessions/">

`crit` manages a background daemon for seamless multi-round reviews:

1. **First `crit`**: starts background daemon (`crit _serve`), opens browser, blocks for feedback
2. **Subsequent `crit`**: connects to existing daemon (same cwd + args), signals round-complete, blocks
3. **`crit plan.md`**: looks up daemon by hash(cwd + "plan.md") — reuses if alive, starts new if dead
4. **Ctrl+C**: kills the daemon the client started
5. **`crit stop`**: stops daemon for current cwd; `crit stop --all` stops every daemon. Both ask for a graceful stop via `POST /api/shutdown` first and fall back to signals
6. **Approve**: the approving client asks for `POST /api/shutdown`, waits for the daemon to exit, and only then applies `cleanup_on_approve`, under the session lock and only if no other daemon took the key over. A stopping daemon can still write the review, so never remove it earlier
7. **Lifetime**: daemon runs until approved or killed (Ctrl+C, `crit stop`, or SIGINT/SIGTERM/SIGHUP). No idle timeout — walking away from a review session is fine.

### Deferred initialization & readiness

The daemon signals readiness (via OS pipe) as soon as the HTTP port is bound, but session init (git, file reads) continues in the background. Until `SetSession()` is called, most endpoints return **503 Service Unavailable**.

**Any client connecting to a daemon must poll `/api/session` until it stops returning 503 before calling other endpoints.** See `runReviewClient` and `runReviewClientRaw` for the canonical readiness loop. Skipping this poll causes races where endpoints return 503, and error-fallback paths may silently allow/approve when they shouldn't.

### Session registry

Daemon state in `<state>/sessions/` (the state folder, `userdirs.StateDir`), one file per session. New daemons register in the current state folder; lookups (`FindAliveSession`, `ListAllSessions`, `crit stop`, `crit cleanup`) read every state folder (`userdirs.StateDirs`), since a daemon started with another `XDG_STATE_HOME` registers elsewhere.
- Git mode (no args): `sha256(cwd + "\0" + branch)[:12]`
- File mode (args present): `sha256(cwd + "\0" + args...)[:12]` (branch excluded — file reviews aren't branch-dependent)

Session file: `{"pid", "port", "cwd", "args", "branch", "review_path", "started_at"}`. Review data lives at `<state>/reviews/<key>/` (same key).

`crit _serve` runs the server in foreground (used by daemon spawning, not user-facing).

### Resuming a dead session

The session file is deleted as soon as its daemon dies, so a stopped session can only be found through its review folder. `review.json` therefore records `cwd` alongside `cli_args`: the session key is a hash of the cwd, so the directory cannot be recovered from the key. `crit resume` lists the folders under every state folder's `reviews/` and hands the chosen key to `crit --session <id>`, which rebuilds the `_serve` argv (`daemonArgsForReconnect`) and respawns the daemon in the recorded directory via `StartDaemonInDir`. Reviews written before the `cwd` field existed resume in the current directory, as they always did.
</important>

<important if="you are reviewing code or evaluating audit findings for this project">

Calibrate against the tool's actual scale before flagging issues. False-positive filters:

- **"Real problem at this scale?"** Localhost-only, single-user CLI. Patterns that matter for cloud services (context propagation, map-based lookups, connection pooling) often don't apply. Typical sessions: 5–50 files, <50 comments.
- **"Does the execution model make this possible?"** JavaScript is single-threaded — there are no race conditions between synchronous scope assignments and async fetches. Verify the threading model before claiming races.
- **"Realistic inputs?"** Markdown files can be 10,000+ lines (AI-generated plans) — perf concerns for large markdown are legitimate. Perf concerns for file lists or comment lists are not.
- **"Simpler than the duplication?"** For a single-file vanilla JS app and a flat Go CLI, inline code is often clearer than extracted helpers. Don't abstract for fewer than 3 call sites.

Project-specific calibration:

- **Unexport what isn't needed.** This is `package main` (a binary, not a library). If a function/type is only used within the package, it should be unexported.
- **Don't add `context.Context` to local git operations.** All git commands here are read-only local ops (diff, status, log, rev-parse). They complete in milliseconds and don't touch the network. The one path that benefits from context (`fileDiffUnifiedCtx` for lazy loading) already has it.
- **O(n) scans over file lists are fine.** A linear scan of `fileByPathLocked` is nanoseconds. Don't add map indices unless profiling shows a real bottleneck.
- **Mechanical duplication can be OK.** Comment CRUD (review vs file-scoped) is structurally identical but stable. Don't abstract stable boilerplate unless adding new operations would grow the duplication.
- **Don't fight browser built-ins.** `EventSource` auto-reconnects natively. `<details>`/`<summary>` handles keyboard natively. Don't reimplement.
</important>

<important if="you are about to claim work is complete — pre-completion checklist">

These issues recur in AI-generated code for this project. Only items NOT caught by automated tooling (golangci-lint, ESLint, Stylelint, axe-core) are listed.

### Go backend
1. Forgetting to clear review-level comments when clearing file comments
2. Missing fields in struct construction (silent data loss)
3. Creating wrapper functions that just delegate
4. Inline reimplementation of existing helper functions
5. Mixing `git status --porcelain` and `git diff --name-status` inconsistently
6. Not validating daemon health check response body

### Frontend JS
1. Missing `aria-label` on icon-only buttons (axe-core catches in E2E, but prevent at source)
2. Not checking `response.ok` after `fetch()`
3. Not resetting navigation state on context changes
4. SSE handlers re-fetching more data than changed
5. Async operations without dedup guards when triggerable from multiple sources
6. `.remove()` on elements with CSS exit animations (use animationend)

### Frontend CSS
1. Not defining new CSS variables in all 4 theme blocks
2. Leaving dead selectors after renaming CSS classes or DOM IDs
3. Referencing undefined CSS variables (check-css-vars.sh catches in pre-commit)
</important>

<important if="you are compacting context or summarizing this session">

Always preserve:
- The list of files modified in this session
- Any unresolved review comments or crit feedback
- The current phase of any multi-phase workflow (review, ship, audit)
- Which worktree you're working in
</important>
