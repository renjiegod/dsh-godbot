#!/bin/sh
# Build the versioned installer helpers using the release publisher's public key.
# Publish these exact files before activating their digest pins in install.sh.
set -eu
[ "$#" -eq 2 ] || { echo "usage: $0 PUBLIC_KEY_FILE OUT_DIR" >&2; exit 2; }
publisher=$(cat "$1")
case "$publisher" in
  *[!A-Za-z0-9+/=]*) echo 'Expected one base64 Ed25519 public key.' >&2; exit 2 ;;
esac
[ "${#publisher}" -eq 44 ] || { echo 'Expected one base64 Ed25519 public key.' >&2; exit 2; }
mkdir -p "$2"
out=$(cd "$2" && pwd)
cd "$(git rev-parse --show-toplevel)"

for platform in darwin-arm64 darwin-amd64 linux-arm64 linux-amd64; do
  os=${platform%-*} arch=${platform#*-}
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -buildvcs=false -trimpath \
    -ldflags "-s -w -X github.com/renjiegod/godbot/internal/update.publisherKeys=$publisher" \
    -o "$out/godbot-install-$platform" ./cmd/godbot-install
done
(cd "$out" && shasum -a 256 godbot-install-darwin-arm64 godbot-install-darwin-amd64 \
  godbot-install-linux-arm64 godbot-install-linux-amd64)
