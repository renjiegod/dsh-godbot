#!/bin/sh
# Run the real installer with a locally built bootstrap that trusts the fixture key.
set -eu
[ "$#" -eq 2 ] || { echo "usage: $0 API BOOTSTRAP_DIR" >&2; exit 2; }
here=$(cd "$(dirname "$0")" && pwd)
case $(uname -s) in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) echo 'Unsupported smoke test system.' >&2; exit 2 ;;
esac
case $(uname -m) in
  arm64|aarch64) arch=arm64 ;;
  x86_64|amd64) arch=amd64 ;;
  *) echo 'Unsupported smoke test processor.' >&2; exit 2 ;;
esac
fixture="$2/godbot-install-$os-$arch"
[ -f "$fixture" ] || { echo "Missing fixture bootstrap $fixture" >&2; exit 1; }
if command -v sha256sum >/dev/null 2>&1; then
  checksum=$(sha256sum "$fixture")
else
  checksum=$(shasum -a 256 "$fixture")
fi
pin=${checksum%% *}
temp=$(mktemp -d)
trap 'rm -rf "$temp"' EXIT
sed -e "s|^    $os/$arch) bootstrap_sha=[^ ]* ;;|    $os/$arch) bootstrap_sha=$pin ;;|" \
    -e 's|^  bootstrap_url=.*|  bootstrap_url="$GODBOT_FIXTURE_API/bootstrap/godbot-install-$os-$arch"|' \
    "$here/install.sh" > "$temp/install.sh"
GODBOT_FIXTURE_API=${1%/} GODBOT_UPDATE_API=${1%/} sh "$temp/install.sh"
