#!/usr/bin/env bash
# End-to-end integration test runner for crit ↔ crit-web share flow.
# Builds crit, starts a local crit-web, runs share integration tests, tears down.
#
# Usage:
#   ./scripts/e2e-share.sh                  # self-hosted crit-web, all share tests
#   ./scripts/e2e-share.sh --hosted         # hosted crit-web (no SELFHOSTED)
#   ./scripts/e2e-share.sh --old-web <dir>  # also start an older crit-web from <dir>
#   ./scripts/e2e-share.sh -run TestFoo     # pass extra args to go test
#   ./scripts/e2e-share.sh --skip-web       # assume crit-web already running
#   ./scripts/e2e-share.sh --serve          # start crit-web and keep it running (no tests)
#
# Environment: CRIT_WEB_DIR, CRIT_WEB_PORT, DB_NAME, CRIT_OLD_WEB_DIR,
# CRIT_OLD_WEB_PORT, CRIT_OLD_WEB_DB_NAME, CRIT_OLD_BINARY (see scripts/CLAUDE.md).
set -euo pipefail

CRIT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
WEB_DIR="$(cd "${CRIT_WEB_DIR:-$CRIT_DIR/../crit-web}" && pwd)"
MISE="$(command -v mise || echo /opt/homebrew/bin/mise)"

WEB_PORT="${CRIT_WEB_PORT:-4001}"
WEB_URL="http://localhost:$WEB_PORT"
OLD_WEB_DIR="${CRIT_OLD_WEB_DIR:-}"
OLD_WEB_PORT="${CRIT_OLD_WEB_PORT:-$((WEB_PORT + 1))}"
OLD_WEB_URL=""
MODE="selfhosted"
SKIP_WEB=false
SERVE_ONLY=false
GO_TEST_ARGS=()
PIDS=()
PORTS=()

# Parse our flags vs go test args
while [ $# -gt 0 ]; do
  case "$1" in
    --skip-web) SKIP_WEB=true ;;
    --serve) SERVE_ONLY=true ;;
    --hosted) MODE="hosted" ;;
    --old-web)
      if [ $# -lt 2 ]; then
        echo "✗ --old-web needs a crit-web directory"
        exit 2
      fi
      OLD_WEB_DIR="$2"
      shift
      ;;
    --old-web=*) OLD_WEB_DIR="${1#--old-web=}" ;;
    *) GO_TEST_ARGS+=("$1") ;;
  esac
  shift
done

# db_name_for <dir> <prefix>: <prefix>_<branch of the checkout at dir>, so two
# worktrees running the suite at once never share (or reset) a database.
db_name_for() {
  local branch
  branch="$(git -C "$1" rev-parse --abbrev-ref HEAD 2>/dev/null || echo main)"
  branch="$(printf '%s' "$branch" | tr '[:upper:]' '[:lower:]' | tr -c 'a-z0-9\n' '_')"
  printf '%s_%s' "$2" "$branch" | cut -c1-63
}

WEB_DB="${DB_NAME:-$(db_name_for "$WEB_DIR" crit_e2e)}"

cleanup() {
  local pid port
  for pid in "${PIDS[@]+"${PIDS[@]}"}"; do
    echo "→ Stopping crit-web (pid $pid)..."
    # Each server runs in its own process group (set -m): stop mise, mix and
    # the BEAM together.
    kill -- -"$pid" 2>/dev/null || kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  done
  # Anything still listening on a test port is ours.
  for port in "${PORTS[@]+"${PORTS[@]}"}"; do
    lsof -ti tcp:"$port" -sTCP:LISTEN 2>/dev/null | xargs kill 2>/dev/null || true
  done
}
trap cleanup EXIT

# web_env <dir> <db> <port> <cmd...>: run a crit-web command with its mise
# toolchain. Variables go through `env` after `mise exec`: mise's own [env]
# would otherwise win over exported ones (DB_NAME would fall back to crit_dev).
web_env() {
  local dir="$1" db="$2" port="$3"
  shift 3
  local extra=(E2E=true PORT="$port" DB_NAME="$db" START_GITHUB_STARS=false START_CHANGELOG=false)
  if [ "$MODE" = "selfhosted" ]; then
    extra+=(SELFHOSTED=true ADMIN_PASSWORD=test)
  fi
  (cd "$dir" && "$MISE" exec -- env MIX_ENV=dev "${extra[@]}" "$@")
}

# start_web <dir> <db> <port>: reset the database and start Phoenix in the
# background. Sets STARTED_PID.
start_web() {
  local dir="$1" db="$2" port="$3"
  if lsof -ti tcp:"$port" >/dev/null 2>&1; then
    echo "✗ Port $port already in use. Use --skip-web if crit-web is already running."
    exit 1
  fi
  echo "→ Starting crit-web ($MODE) from $dir on :$port (database $db)..."
  local log
  log="$(mktemp)"
  if ! { web_env "$dir" "$db" "$port" mix deps.get &&
    { web_env "$dir" "$db" "$port" mix ecto.drop --force || true; } &&
    web_env "$dir" "$db" "$port" mix ecto.setup; } >"$log" 2>&1; then
    cat "$log"
    echo "✗ Could not set up crit-web in $dir"
    exit 1
  fi
  rm -f "$log"
  set -m
  web_env "$dir" "$db" "$port" mix phx.server &
  STARTED_PID=$!
  set +m
  PIDS+=("$STARTED_PID")
  PORTS+=("$port")
}

wait_web() {
  local url="$1" pid="$2" _
  echo "→ Waiting for $url..."
  for _ in $(seq 1 120); do
    if curl -sf "$url/health" >/dev/null 2>&1; then
      echo "→ crit-web ready at $url"
      return 0
    fi
    if ! kill -0 "$pid" 2>/dev/null; then
      echo "✗ crit-web process died"
      exit 1
    fi
    sleep 1
  done
  echo "✗ crit-web at $url failed to start within 120s"
  exit 1
}

# 1. Build crit
echo "→ Building crit..."
(cd "$CRIT_DIR" && "$MISE" exec -- make build -j)

# 2. Start crit-web (unless --skip-web)
if [ "$SKIP_WEB" = false ]; then
  start_web "$WEB_DIR" "$WEB_DB" "$WEB_PORT"
  WEB_PID=$STARTED_PID
  if [ -n "$OLD_WEB_DIR" ]; then
    OLD_WEB_DIR="$(cd "$OLD_WEB_DIR" && pwd)"
    OLD_DB="${CRIT_OLD_WEB_DB_NAME:-$(db_name_for "$OLD_WEB_DIR" crit_e2e_oldweb)}"
    start_web "$OLD_WEB_DIR" "$OLD_DB" "$OLD_WEB_PORT"
    OLD_WEB_PID=$STARTED_PID
  fi
  wait_web "$WEB_URL" "$WEB_PID"
  if [ -n "$OLD_WEB_DIR" ]; then
    wait_web "http://localhost:$OLD_WEB_PORT" "$OLD_WEB_PID"
  fi
fi
if [ -n "$OLD_WEB_DIR" ]; then
  OLD_WEB_URL="http://localhost:$OLD_WEB_PORT"
fi

# 3. Serve-only mode: keep running for manual testing
if [ "$SERVE_ONLY" = true ]; then
  echo "✓ crit-web ($MODE) running at $WEB_URL (Ctrl+C to stop)"
  [ -n "$OLD_WEB_URL" ] && echo "  older crit-web at $OLD_WEB_URL"
  echo "  crit binary: $CRIT_DIR/crit"
  echo "  Usage: CRIT_SHARE_URL=$WEB_URL CRIT_AUTH_TOKEN='' $CRIT_DIR/crit share -o /tmp/test plan.md"
  wait
  exit 0
fi

# 4. Run integration tests
echo "→ Running share integration tests ($MODE)..."
cd "$CRIT_DIR"
CRIT_SHARE_URL="$WEB_URL" \
CRIT_WEB_URL="$WEB_URL" \
CRIT_WEB_MODE="$MODE" \
CRIT_OLD_WEB_URL="$OLD_WEB_URL" \
CRIT_OLD_BINARY="${CRIT_OLD_BINARY:-}" \
CRIT_BINARY="$CRIT_DIR/crit" \
CRIT_AUTH_TOKEN="" \
  "$MISE" exec -- go test -tags integration -run TestShareSync -v -count=1 "${GO_TEST_ARGS[@]+"${GO_TEST_ARGS[@]}"}" ./...

echo "✓ All share integration tests passed ($MODE)"
