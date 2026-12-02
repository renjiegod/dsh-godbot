#!/bin/sh
# Real systemd user-service smoke in a privileged Debian container with systemd as PID 1.
#   scripts/go-rewrite/systemd-smoke/run.sh API   (API: fake-release-feed.py reachable as host.docker.internal)
set -eu
here=$(cd "$(dirname "$0")" && pwd)
api=$1
docker build -q -t godbot-smoke-systemd:bookworm "$here" >/dev/null
docker rm -f godbot-systemd-smoke >/dev/null 2>&1 || true
docker run -d --name godbot-systemd-smoke --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw \
  -v "$here/..:/scripts:ro" --tmpfs /run --tmpfs /run/lock godbot-smoke-systemd:bookworm >/dev/null
trap 'docker rm -f godbot-systemd-smoke >/dev/null 2>&1' EXIT
docker exec godbot-systemd-smoke sh -c "timeout 60 systemctl is-system-running --wait >/dev/null; useradd -m -s /bin/sh smoke && loginctl enable-linger smoke
uid=\$(id -u smoke); for i in \$(seq 1 100); do [ -S /run/user/\$uid/bus ] && break; sleep 0.2; done
runuser -u smoke -- env HOME=/home/smoke XDG_RUNTIME_DIR=/run/user/\$uid DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/\$uid/bus PATH=/usr/local/bin:/usr/bin:/bin sh /scripts/systemd-smoke/smoke-user-service.sh $api /scripts"
