#!/bin/sh
# Build the four platform archives of one Godbot version, list them in SHA256SUMS and
# sign that list for `godbot update`.
#
#   scripts/go-rewrite/package-host.sh VERSION OUT_DIR PUBLISHER_KEY_FILE
#
# The key file is the base64 ed25519 seed made by `go run ./internal/update/signtool keygen`.
# Its public key is built into every binary as the trusted publisher. macOS release
# builds are additionally code-signed on the release machine (verify-macos-signature.sh).
set -eu
[ $# -eq 3 ] || { echo "usage: $0 VERSION OUT_DIR PUBLISHER_KEY_FILE" >&2; exit 2; }
version=$1 out=$2 key=$3
cd "$(git rev-parse --show-toplevel)"
pub=$(go run ./internal/update/signtool public "$key")
rev=$(git rev-parse HEAD)
mkdir -p "$out"
for platform in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64; do
  goos=${platform%/*} goarch=${platform#*/}
  stage=$(mktemp -d)
  CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch go build -trimpath \
    -ldflags "-X main.version=$version -X github.com/renjiegod/godbot/internal/app.revision=$rev -X github.com/renjiegod/godbot/internal/update.publisherKeys=$pub" \
    -o "$stage/godbot" ./cmd/godbot
  cp LICENSE THIRD_PARTY_NOTICES "$stage/"
  # No extended attributes or Mac metadata: GNU tar warns about macOS provenance headers.
  if tar --version 2>/dev/null | grep -q bsdtar; then plain="--no-xattrs --no-mac-metadata --no-acls"; else plain=""; fi
  # shellcheck disable=SC2086
  COPYFILE_DISABLE=1 tar $plain -C "$stage" -czf "$out/godbot-$version-$goos-$goarch.tar.gz" godbot LICENSE THIRD_PARTY_NOTICES
  rm -rf "$stage"
done
(cd "$out" && for f in godbot-"$version"-*.tar.gz; do printf '%s  %s\n' "$(shasum -a 256 "$f" | awk '{print $1}')" "$f"; done) > "$out/SHA256SUMS"
go run ./internal/update/signtool sign "$key" "$out/SHA256SUMS" > "$out/SHA256SUMS.sig"
cp scripts/go-rewrite/install.sh "$out/install.sh"
echo "$out"
