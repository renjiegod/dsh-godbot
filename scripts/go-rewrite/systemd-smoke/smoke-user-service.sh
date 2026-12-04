#!/bin/sh
# Install the systemd user service, check it runs with only allowed variables, update and roll back with restarts, uninstall.
# Usage (inside the container, as the smoke user): sh smoke-user-service.sh API SCRIPTS_DIR BOOTSTRAP_DIR
set -eu
api=$1 scripts=$2 bootstrap=$3
unit=io.github.renjiegod.godbot.service
root=$(mktemp -d); bin="$root/bin/godbot"; export GODBOT_HOME="$root/godbot-home"
fail() { echo "FAILED: $*"; systemctl --user status $unit --no-pager 2>&1 | tail -15; exit 1; }
mainpid() { systemctl --user show -p MainPID --value $unit; }
up() {
  for i in $(seq 1 100); do
    out=$(wget -O /dev/null http://127.0.0.1:3097/api/godbot/session 2>&1 || true)
    case "$out" in *refused*) sleep 0.1 ;; *) return 0 ;; esac
  done
  return 1
}
GODBOT_VERSION=1.0.0-smoke.1 GODBOT_BIN_DIR="$root/bin" GODBOT_NO_SERVICE=1 \
  sh "$scripts/smoke-install-fixture.sh" "$api" "$bootstrap" >/dev/null || fail install
# A variable that must not reach the service.
SMOKE_API_KEY=leak "$bin" service install --listen 127.0.0.1:3097 >/dev/null || fail "service install"
systemctl --user is-active --quiet $unit || fail "unit not active"
up || fail "not listening"
p1=$(mainpid)
envs=$(tr '\0' '\n' < /proc/$p1/environ | cut -d= -f1 | sort -u | tr '\n' ' ')
case "$envs" in *SMOKE_API_KEY*) fail "a credential reached the service";; esac
echo "installed: pid=$p1 version=$("$bin" --version) env=[$envs]"
GODBOT_UPDATE_API=$api "$bin" update apply >/dev/null || fail "update apply"
"$bin" service restart >/dev/null || fail restart
up || fail "not listening after update"
p2=$(mainpid); [ "$p2" != "$p1" ] && [ "$p2" != 0 ] || fail "restart kept pid"
echo "updated: pid=$p2 version=$("$bin" --version) exe=$(readlink /proc/$p2/exe)"
"$bin" update rollback >/dev/null || fail rollback
"$bin" service restart >/dev/null || fail "restart after rollback"
up || fail "not listening after rollback"
p3=$(mainpid); [ "$p3" != "$p2" ] && [ "$p3" != 0 ] || fail "restart kept pid"
echo "rolled back: pid=$p3 version=$("$bin" --version)"
"$bin" service uninstall >/dev/null || fail uninstall
systemctl --user is-active --quiet $unit && fail "unit still active"
[ -e "$HOME/.config/systemd/user/$unit" ] && fail "unit file left"
sleep 0.5
out=$(wget -O /dev/null http://127.0.0.1:3097/api/godbot/session 2>&1 || true)
case "$out" in *refused*) ;; *) fail "port still open after uninstall: $out" ;; esac
echo "uninstalled: unit inactive and removed, port closed"
echo PASS
