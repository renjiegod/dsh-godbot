#!/bin/sh
# Install the standalone Godbot host for this user.
#
#   curl -fsSL https://github.com/renjiegod/godbot-host-releases/releases/latest/download/install.sh | sh
#
# Variables: GODBOT_VERSION (a version instead of the latest release), GODBOT_BIN_DIR
# (default ~/.local/bin), GODBOT_UPDATE_API (another server answering like the GitHub
# API), GODBOT_NO_SERVICE=1 (do not install the user service).
#
# The archive must match the SHA-256 its release lists in SHA256SUMS. Later updates are
# installed by `godbot update`, which also checks the publisher signature on that list.
set -eu

repo=renjiegod/godbot-host-releases
api=${GODBOT_UPDATE_API:-https://api.github.com}
api=${api%/}
bin_dir=${GODBOT_BIN_DIR:-$HOME/.local/bin}

fail() { echo "godbot install: $*" >&2; exit 1; }

case $(uname -s) in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) fail "unsupported system $(uname -s); Godbot runs on macOS and Linux" ;;
esac
case $(uname -m) in
  arm64 | aarch64) arch=arm64 ;;
  x86_64 | amd64) arch=amd64 ;;
  *) fail "unsupported processor $(uname -m)" ;;
esac

fetch() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 3 -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$2" "$1"
  else
    fail "curl or wget is needed"
  fi
}

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM

if [ -n "${GODBOT_VERSION:-}" ]; then
  fetch "$api/repos/$repo/releases/tags/v${GODBOT_VERSION#v}" "$tmp/release.json"
else
  fetch "$api/repos/$repo/releases/latest" "$tmp/release.json"
fi
tag=$(tr ',' '\n' < "$tmp/release.json" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)
[ -n "$tag" ] || fail "the release feed named no version"
version=${tag#v}
archive="godbot-$version-$os-$arch.tar.gz"

asset_url() {
  tr ',' '\n' < "$tmp/release.json" | sed -n 's/.*"browser_download_url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | grep "/$1\$" | head -n 1
}
archive_url=$(asset_url "$archive")
sums_url=$(asset_url SHA256SUMS)
[ -n "$archive_url" ] || fail "release $tag has no $archive"
[ -n "$sums_url" ] || fail "release $tag has no SHA256SUMS"

echo "Downloading Godbot $version for $os/$arch"
fetch "$archive_url" "$tmp/$archive"
fetch "$sums_url" "$tmp/SHA256SUMS"
want=$(awk -v n="$archive" '$2 == n || $2 == "*" n {print $1; exit}' "$tmp/SHA256SUMS")
[ -n "$want" ] || fail "SHA256SUMS lists no $archive"
got=$(sha256 "$tmp/$archive")
[ "$want" = "$got" ] || fail "$archive does not match its SHA-256"

mkdir -p "$tmp/unpacked" "$bin_dir"
tar -xzf "$tmp/$archive" -C "$tmp/unpacked" godbot
[ -f "$tmp/unpacked/godbot" ] || fail "the archive holds no godbot executable"
reported=$("$tmp/unpacked/godbot" --version 2>/dev/null || true)
[ "$reported" = "godbot $version" ] || fail "the downloaded godbot reports '$reported', expected 'godbot $version'"

# One rename, so a running service never sees a half-written file.
cp "$tmp/unpacked/godbot" "$bin_dir/.godbot.new.$$"
chmod 0755 "$bin_dir/.godbot.new.$$"
mv -f "$bin_dir/.godbot.new.$$" "$bin_dir/godbot"
echo "Installed $bin_dir/godbot ($version)"

if [ "${GODBOT_NO_SERVICE:-}" != 1 ]; then
  "$bin_dir/godbot" service install --managed --bin "$bin_dir/godbot" >/dev/null
  echo "Started the Godbot service at http://127.0.0.1:3090"
fi
case ":$PATH:" in
  *":$bin_dir:"*) ;;
  *) echo "Add $bin_dir to PATH to run godbot from a shell." ;;
esac
