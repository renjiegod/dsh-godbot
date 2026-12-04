#!/bin/sh
# Install, start, update and roll back Godbot on this machine against a release feed.
#
#   smoke-install-update.sh API BOOTSTRAP_DIR FROM_VERSION TO_VERSION [BAD_API]
#
# API answers like the GitHub API (scripts/go-rewrite/fake-release-feed.py). BAD_API, if
# given, serves the same releases with a SHA256SUMS signature from another key; the
# update must then be refused. Everything happens under a fresh temporary HOME.
set -eu
[ "$#" -ge 4 ] && [ "$#" -le 5 ] || { echo "usage: $0 API BOOTSTRAP_DIR FROM_VERSION TO_VERSION [BAD_API]" >&2; exit 2; }
api=$1 bootstrap=$2 from=$3 to=$4 bad=${5:-}
here=$(cd "$(dirname "$0")" && pwd)
root=$(mktemp -d)
pid=
cleanup() {
  if [ -n "$pid" ]; then
    kill -TERM "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  fi
  rm -rf "$root"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
export HOME="$root/home" GODBOT_HOME="$root/godbot-home"
mkdir -p "$HOME"
bin="$root/bin/godbot"
platform="$(uname -s)/$(uname -m)"
step() { echo "[$platform] $*"; }
fail() { echo "[$platform] FAILED: $*" >&2; exit 1; }
version_is() { [ "$("$bin" --version)" = "godbot $1" ] || fail "expected godbot $1, got $("$bin" --version)"; }
get() {
  if command -v curl >/dev/null 2>&1; then curl -fsS -L -o /dev/null "$1"; else wget -q -O /dev/null "$1"; fi
}

start() {
  log="$root/serve-$1.log"
  "$bin" serve --listen 127.0.0.1:0 --no-open > "$log" 2>&1 &
  pid=$!
  i=0
  until grep -q 'listening at http' "$log"; do
    i=$((i + 1))
    [ $i -le 300 ] || { cat "$log"; fail "serve did not start ($1)"; }
    sleep 0.1
  done
  url=$(grep -o 'http://[^ ]*' "$log" | head -n 1)
  get "$url" || fail "the login link did not load ($1)"
  kill -TERM $pid
  wait $pid || fail "serve did not stop cleanly ($1)"
  pid=
  step "started and stopped $("$bin" --version) ($1)"
}

step "install $from"
GODBOT_VERSION=$from GODBOT_BIN_DIR="$root/bin" GODBOT_NO_SERVICE=1 sh "$here/smoke-install-fixture.sh" "$api" "$bootstrap"
version_is "$from"
start installed

step "check"
GODBOT_UPDATE_API=$api "$bin" update check | grep -q '"available": true' || fail "the update was not offered"

if [ -n "$bad" ]; then
  step "apply from a feed signed by another key"
  if GODBOT_UPDATE_API=$bad "$bin" update apply > "$root/bad.json" 2> "$root/bad.err"; then fail "a wrongly signed update was installed"; fi
  grep -q 'no trusted key' "$root/bad.err" || { cat "$root/bad.err"; fail "unexpected refusal"; }
  version_is "$from"
fi

step "apply $to"
GODBOT_UPDATE_API=$api "$bin" update apply > "$root/apply.json"
version_is "$to"
[ -x "$GODBOT_HOME/versions/$from/godbot" ] || fail "the replaced version was not kept"
start updated

step "rollback"
"$bin" update rollback > "$root/rollback.json"
version_is "$from"
start "rolled back"

step "update again after rollback"
GODBOT_UPDATE_API=$api "$bin" update apply --version "$to" > /dev/null
version_is "$to"
step "PASS"
