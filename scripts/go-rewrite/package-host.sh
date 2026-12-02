#!/bin/sh
# Build the four platform archives of one Godbot version, list them in SHA256SUMS and
# sign that list for `godbot update`.
#
#   scripts/go-rewrite/package-host.sh VERSION OUT_DIR PUBLISHER_KEY_FILE
#
# The key file is the base64 ed25519 seed made by `go run ./internal/update/signtool keygen`.
# Its public key is built into every binary as the trusted publisher. Set
# GODBOT_MACOS_SIGN_IDENTITY on the release machine to sign both macOS binaries
# with the repository's pinned certificate before generating the archive hashes.
set -eu
[ $# -eq 3 ] || { echo "usage: $0 VERSION OUT_DIR PUBLISHER_KEY_FILE" >&2; exit 2; }
version=$1 out=$2 key=$3
cd "$(git rev-parse --show-toplevel)"
macos_identity=${GODBOT_MACOS_SIGN_IDENTITY:-}
if [ -n "$macos_identity" ] && [ "$(uname -s)" != Darwin ]; then
  echo 'Signing the macOS releases needs a macOS build machine.' >&2
  exit 1
fi
pub=$(go run ./internal/update/signtool public "$key")
rev=$(git rev-parse HEAD)
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
assets="$scratch/assets"
mkdir -p "$assets"
for platform in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64; do
  goos=${platform%/*} goarch=${platform#*/}
  stage="$scratch/$goos-$goarch"
  mkdir "$stage"
  CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch go build -trimpath \
    -ldflags "-X main.version=$version -X github.com/renjiegod/godbot/internal/app.revision=$rev -X github.com/renjiegod/godbot/internal/update.publisherKeys=$pub" \
    -o "$stage/godbot" ./cmd/godbot
  if [ "$goos" = darwin ] && [ -n "$macos_identity" ]; then
    /usr/bin/codesign --force --sign "$macos_identity" --identifier io.github.renjiegod.godbot --timestamp=none -- "$stage/godbot"
    sh scripts/go-rewrite/verify-macos-signature.sh "$stage/godbot"
  fi
  cp LICENSE THIRD_PARTY_NOTICES "$stage/"
  # No extended attributes or Mac metadata: GNU tar warns about macOS provenance headers.
  if tar --version 2>/dev/null | grep -q bsdtar; then plain="--no-xattrs --no-mac-metadata --no-acls"; else plain=""; fi
  # shellcheck disable=SC2086
  COPYFILE_DISABLE=1 tar $plain -C "$stage" -czf "$assets/godbot-$version-$goos-$goarch.tar.gz" godbot LICENSE THIRD_PARTY_NOTICES
done
(cd "$assets" && for f in godbot-"$version"-*.tar.gz; do printf '%s  %s\n' "$(shasum -a 256 "$f" | awk '{print $1}')" "$f"; done) > "$assets/SHA256SUMS"
go run ./internal/update/signtool sign "$key" "$assets/SHA256SUMS" > "$assets/SHA256SUMS.sig"
cp scripts/go-rewrite/install.sh "$assets/install.sh"
mkdir -p "$out"
mv "$assets/"* "$out/"
echo "$out"
