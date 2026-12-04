#!/bin/sh
# Install the standalone Godbot host and start its managed user service.
#
# GODBOT_VERSION selects an exact release. GODBOT_BIN_DIR defaults to ~/.local/bin.
# GODBOT_UPDATE_API overrides the GitHub API for the verified bootstrap.
# GODBOT_NO_SERVICE=1 installs only the CLI. GODBOT_NO_OPEN=1 skips browser launch.
set -eu

repo=renjiegod/godbot

fail() { printf 'godbot install: %s\n' "$*" >&2; exit 1; }

fetch() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q --tries=4 --timeout=20 -O "$2" "$1"
  else
    fail 'curl or wget is required.'
  fi
}

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    fail 'sha256sum or shasum is required.'
  fi
}

append_path_config() {
  if grep -Fqx '# Godbot CLI path' "$1" 2>/dev/null; then
    return 0
  fi
  cat >> "$1"
}

configure_posix_path() {
  append_path_config "$1" <<'PROFILE'

# Godbot CLI path
case ":${PATH:-}:" in
  *":$HOME/.local/bin:"*) ;;
  *) export PATH="$HOME/.local/bin${PATH:+:$PATH}" ;;
esac
PROFILE
}

configure_path() {
  [ "$bin_dir" = "$HOME/.local/bin" ] || return 1
  shell=${SHELL:-sh}
  case "${shell##*/}" in
    zsh) configure_posix_path "${ZDOTDIR:-$HOME}/.zshrc" ;;
    bash)
      login_profile="$HOME/.profile"
      if [ -f "$HOME/.bash_profile" ]; then
        login_profile="$HOME/.bash_profile"
      elif [ -f "$HOME/.bash_login" ]; then
        login_profile="$HOME/.bash_login"
      fi
      configure_posix_path "$login_profile" && configure_posix_path "$HOME/.bashrc"
      ;;
    fish)
      config_dir="${XDG_CONFIG_HOME:-$HOME/.config}/fish/conf.d"
      mkdir -p "$config_dir" && append_path_config "$config_dir/godbot-path.fish" <<'PROFILE'

# Godbot CLI path
if not contains -- "$HOME/.local/bin" $PATH
    set -gx PATH "$HOME/.local/bin" $PATH
end
PROFILE
      ;;
    sh | dash | ksh) configure_posix_path "$HOME/.profile" ;;
    *) return 1 ;;
  esac
}

prepare_path() {
  case ":${PATH:-}:" in
    *":$bin_dir:"*) ;;
    *)
      if configure_path; then
        printf '%s\n' 'Open a new terminal to use godbot from any directory.'
      else
        printf 'Add %s to PATH to use godbot from any directory.\n' "$bin_dir"
      fi
      ;;
  esac
}

release_lock() {
  [ -z "$tmp" ] || rm -rf "$tmp"
  case "$lock_method" in
    shlock) rm -f "$state_dir/install.pid" ;;
    directory) rmdir "$state_dir/install.lockdir" ;;
  esac
}

acquire_lock() {
  mkdir -p "$state_dir"
  if [ "$os" = darwin ] && command -v shlock >/dev/null 2>&1; then
    shlock -p "$$" -f "$state_dir/install.pid" ||
      fail 'another Godbot installer is running for this user.'
    lock_method=shlock
  elif command -v flock >/dev/null 2>&1; then
    exec 9>>"$state_dir/install.lock"
    flock -n 9 || fail 'another Godbot installer is running for this user.'
  else
    lock_dir="$state_dir/install.lockdir"
    mkdir "$lock_dir" 2>/dev/null ||
      fail "the install lock is held at $lock_dir. If no installer is running, remove that empty directory and retry."
    lock_method=directory
  fi
}

check_service_manager() {
  if [ "$os" = darwin ]; then
    launchctl print "gui/$(id -u)" >/dev/null 2>&1 ||
      fail 'the macOS user service needs a signed-in desktop account. Sign in and retry, or set GODBOT_NO_SERVICE=1.'
  else
    systemctl --user show-environment >/dev/null 2>&1 ||
      fail 'the systemd user service manager is unavailable. Use a session with systemd --user, or set GODBOT_NO_SERVICE=1.'
  fi
}

check_service_slot() {
  if [ -e "$service_file" ] || [ -L "$service_file" ]; then
    reason="a Godbot service already exists at $service_file. Use its original bin directory."
  elif [ "$os" = darwin ]; then
    if launchctl print "gui/$(id -u)/io.github.renjiegod.godbot" >/dev/null 2>&1; then
      reason='a Godbot LaunchAgent is already loaded. Use its original bin directory.'
    else
      [ "$?" -ne 113 ] || return 0
      reason='could not verify the Godbot LaunchAgent is absent.'
    fi
  elif loaded=$(systemctl --user show --property=LoadState --value io.github.renjiegod.godbot.service); then
    [ "$loaded" != not-found ] || return 0
    reason='a Godbot systemd service is already configured. Use its original bin directory.'
  else
    reason='could not verify the Godbot systemd service is absent.'
  fi
  printf 'godbot install: %s\n' "$reason" >&2
  return 1
}

fetch_bootstrap() {
  # The source installer pins each executable before running it. The bootstrap
  # then verifies the publisher signature and asset digest on the host release.
  case "$os/$arch" in
    darwin/arm64) bootstrap_sha=313bec222d9250caad35d3f452111ec36696ca9546c362030530ab603d11f82a ;;
    darwin/amd64) bootstrap_sha=fdb88699fbc85d3faefe9fbbe8e71ec0175ab18e03795621d1edace00a224bb6 ;;
    linux/arm64) bootstrap_sha=8482980664300b133d7b88a23682b57f0a14e24c001d8f3e78f4eddafd4e01cf ;;
    linux/amd64) bootstrap_sha=0d8a0db1774dc90e027556440207c9d7ac7848a93d82b0e9c97897ffff7163cf ;;
  esac
  case "$bootstrap_sha" in
    ''|*[!0-9a-f]*) fail 'this installer has no published bootstrap pin for this platform.' ;;
  esac
  [ "${#bootstrap_sha}" -eq 64 ] || fail 'this installer has an invalid bootstrap pin.'
  bootstrap_url="https://github.com/$repo/releases/download/install-bootstrap-v1/godbot-install-$os-$arch"
  tmp=$(mktemp -d)
  bootstrap="$tmp/godbot-install"
  printf 'Downloading the Godbot installer for %s/%s.\n' "$os" "$arch"
  fetch "$bootstrap_url" "$bootstrap" || fail 'could not download the Godbot installer.'
  [ "$(sha256 "$bootstrap")" = "$bootstrap_sha" ] ||
    fail 'the Godbot installer does not match its pinned SHA-256.'
  chmod 700 "$bootstrap"
}

report_existing() {
  installed=$("$binary" --version) ||
    fail "a file already exists at $binary and could not report its version."
  case "$installed" in
    'godbot '*) printf '%s is already installed at %s.\n' "$installed" "$binary" ;;
    *) fail "a file already exists at $binary. Choose another GODBOT_BIN_DIR." ;;
  esac
  if [ -n "${GODBOT_VERSION:-}" ] && [ "$installed" != "godbot ${GODBOT_VERSION#v}" ]; then
    printf '%s\n' 'Use godbot upgrade to change the installed version.'
  fi
  [ "${GODBOT_NO_SERVICE:-}" != 1 ] || return 0
  status=$("$binary" status) || fail 'could not read the existing Godbot service state.'
  printf '%s\n' "$status"
}

supports_open() {
  "$binary" open --help >/dev/null 2>&1
}

start_and_open() {
  printf '%s\n' 'Starting the Godbot user service.'
  "$binary" start >/dev/null ||
    fail 'the user service could not start. Run the installer again after fixing the service error above.'

  printf '%s\n' 'Waiting for the Godbot workbench.'
  should_open=no
  if [ -t 1 ] && [ "${GODBOT_NO_OPEN:-}" != 1 ] &&
     [ -z "${SSH_CONNECTION:-}${SSH_CLIENT:-}${SSH_TTY:-}" ]; then
    if [ "$os" = darwin ] || [ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ]; then
      should_open=yes
    fi
  fi
  if [ "$should_open" = yes ]; then
    set -- --wait
  else
    set -- --wait --no-open
  fi
  origin=$("$binary" open "$@") ||
    fail 'the workbench did not become ready. Check the service error and whether port 3090 is in use, then retry.'
  printf 'Godbot is ready at %s\n' "$origin"
  quoted_binary=$(printf '%s' "$binary" | sed "s/'/'\\\\''/g")
  if [ -n "${SSH_CONNECTION:-}${SSH_CLIENT:-}${SSH_TTY:-}" ]; then
    listen=${origin#http://}
    port=${listen%/}
    port=${port##*:}
    case "$port" in
      ''|*[!0-9]*) ;;
      *) printf 'From your browser machine run: ssh -N -L 127.0.0.1:%s:127.0.0.1:%s user@host\n' "$port" "$port" ;;
    esac
    printf "On the Godbot host, run '%s' open --print-url, then open that link through the tunnel.\n" "$quoted_binary"
  elif [ "$should_open" = no ]; then
    printf "Run '%s' open to sign in from a desktop session.\n" "$quoted_binary"
  fi
}

main() {
  [ -n "${HOME:-}" ] || fail 'HOME must identify the user installing Godbot.'
  bin_dir=${GODBOT_BIN_DIR:-$HOME/.local/bin}
  case "$bin_dir" in
    /*) ;;
    *) bin_dir="$PWD/$bin_dir" ;;
  esac
  godbot_home=${GODBOT_HOME:-$HOME/.godbot}
  case "$godbot_home" in
    /*) ;;
    *) godbot_home="$PWD/$godbot_home" ;;
  esac
  case $(uname -s) in
    Darwin)
      os=darwin
      service_file="$HOME/Library/LaunchAgents/io.github.renjiegod.godbot.plist"
      ;;
    Linux)
      os=linux
      service_file="$HOME/.config/systemd/user/io.github.renjiegod.godbot.service"
      ;;
    *) fail 'Godbot runs on macOS and Linux.' ;;
  esac
  case $(uname -m) in
    arm64|aarch64) arch=arm64 ;;
    x86_64|amd64) arch=amd64 ;;
    *) fail "Godbot does not support processor $(uname -m)." ;;
  esac

  binary="$bin_dir/godbot"
  pending="$bin_dir/.godbot-install-pending"
  state_dir="$HOME/.local/state/godbot"
  tmp=
  lock_method=
  fresh=no
  umask 077
  trap release_lock EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM
  acquire_lock

  if [ -e "$binary" ] || [ -L "$binary" ]; then
    [ -f "$binary" ] && [ -x "$binary" ] ||
      fail "something already exists at $binary. Choose another GODBOT_BIN_DIR."
    if [ ! -f "$pending" ]; then
      report_existing
      return
    fi
    [ ! -L "$pending" ] && [ "$(cat "$pending")" = "$godbot_home" ] ||
      fail "the unfinished install does not match GODBOT_HOME. Retry with the original settings."
  else
    fresh=yes
    if [ "${GODBOT_NO_SERVICE:-}" != 1 ]; then
      check_service_manager
      check_service_slot || exit 1
    fi
    fetch_bootstrap
    mkdir -p "$bin_dir"
    [ ! -L "$pending" ] || fail "unexpected link at $pending."
    printf '%s\n' "$godbot_home" > "$pending"
    if ! GODBOT_BIN_DIR="$bin_dir" GODBOT_HOME="$godbot_home" "$bootstrap" 9>&-; then
      rm -f "$pending"
      fail 'the verified release could not be installed.'
    fi
  fi

  prepare_path
  if [ "${GODBOT_NO_SERVICE:-}" = 1 ]; then
    printf '%s\n' 'Godbot CLI is ready. The user service was skipped.'
  else
    supports_open ||
      fail 'this release predates direct sign-in. To install the CLI only, retry with GODBOT_NO_SERVICE=1.'
    check_service_manager
    if [ "$fresh" = yes ] && ! check_service_slot; then
      rm -f "$pending"
      exit 1
    fi
    export GODBOT_HOME="$godbot_home"
    start_and_open 9>&-
  fi
  rm -f "$pending"
}

main "$@"
