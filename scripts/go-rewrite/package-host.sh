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
# GODBOT_MACOS_SIGN_KEYCHAIN optionally locates the CLI identity in a dedicated keychain.
# GODBOT_MACOS_SIGN_P12 and GODBOT_MACOS_SIGN_P12_PASSWORD_FILE prepare a keychain for this build.
# Set GODBOT_MACOS_GRAPHICAL_SIGN_IDENTITY, GODBOT_MACOS_ENCODER_DIR and
# GODBOT_MACOS_ENCODER_SOURCES together to add the separately signed arm64
# Computer Host companion from the same build. See macos-computer-bundle.md.
set -eu
[ $# -eq 3 ] || { echo "usage: $0 VERSION OUT_DIR PUBLISHER_KEY_FILE" >&2; exit 2; }
version=$1 out=$2 key=$3
cd "$(git rev-parse --show-toplevel)"
macos_identity=${GODBOT_MACOS_SIGN_IDENTITY:-}
macos_keychain=${GODBOT_MACOS_SIGN_KEYCHAIN:-}
macos_p12=
macos_p12_password_file=
if [ -n "$macos_identity" ]; then
  macos_p12=${GODBOT_MACOS_SIGN_P12:-}
  macos_p12_password_file=${GODBOT_MACOS_SIGN_P12_PASSWORD_FILE:-}
fi
graphical_identity=${GODBOT_MACOS_GRAPHICAL_SIGN_IDENTITY:-}
encoder_dir=${GODBOT_MACOS_ENCODER_DIR:-}
encoder_sources=${GODBOT_MACOS_ENCODER_SOURCES:-}
if [ -n "$macos_identity" ] && [ "$(uname -s)" != Darwin ]; then
  echo 'Signing the macOS releases needs a macOS build machine.' >&2
  exit 1
fi
if [ -n "$macos_p12$macos_p12_password_file" ]; then
  if [ ! -f "$macos_p12" ] || [ ! -r "$macos_p12_password_file" ]; then
    echo 'File-based Mac signing requires both GODBOT_MACOS_SIGN_P12 and GODBOT_MACOS_SIGN_P12_PASSWORD_FILE.' >&2
    exit 1
  fi
elif [ -n "$macos_keychain" ]; then
  case "$macos_keychain" in
    /*) ;;
    *) echo 'GODBOT_MACOS_SIGN_KEYCHAIN must be an absolute path.' >&2; exit 1 ;;
  esac
  if [ -z "$macos_identity" ] || [ ! -f "$macos_keychain" ]; then
    echo 'GODBOT_MACOS_SIGN_KEYCHAIN requires a CLI signing identity and an existing keychain file.' >&2
    exit 1
  fi
fi
if [ -n "$graphical_identity$encoder_dir$encoder_sources" ]; then
  if [ -z "$macos_identity" ] || [ -z "$graphical_identity" ] || [ ! -d "$encoder_dir" ] || [ ! -d "$encoder_sources" ]; then
    echo 'The macOS Computer Host requires both official Apple signing identities and both audited encoder directories.' >&2
    exit 1
  fi
fi
pub=$(go run ./internal/update/signtool public "$key")
rev=$(git rev-parse HEAD)
scratch=$(mktemp -d)
temporary_keychain=
cleanup() {
  if [ -n "$temporary_keychain" ] && [ -f "$temporary_keychain" ]; then
    /usr/bin/security delete-keychain "$temporary_keychain" >/dev/null 2>&1 || :
  fi
  rm -rf "$scratch"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
if [ -n "$macos_p12" ]; then
  temporary_keychain="$scratch/godbot-cli-signing.keychain-db"
  node scripts/go-rewrite/macos-signing-keychain.mjs "$macos_p12" "$macos_p12_password_file" "$temporary_keychain"
  macos_keychain=$temporary_keychain
fi
assets="$scratch/assets"
mkdir -p "$assets"
for platform in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64; do
  goos=${platform%/*} goarch=${platform#*/}
  stage="$scratch/$goos-$goarch"
  mkdir "$stage"
  build_flags="-X main.version=$version -X github.com/renjiegod/godbot/internal/app.revision=$rev -X github.com/renjiegod/godbot/internal/update.publisherKeys=$pub"
  if [ "$platform" = darwin/arm64 ] && [ -n "$graphical_identity" ]; then
    signer_pin=$(cat docs/go-rewrite/macos-graphical-signer.sha256)
    # Keep the CLI minimum OS even though the bundled graphical entry requires 14.2.
    CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 MACOSX_DEPLOYMENT_TARGET=12.0 \
      CGO_CFLAGS="${CGO_CFLAGS:--O2 -g} -mmacosx-version-min=12.0 -Werror=unguarded-availability-new" \
      CGO_LDFLAGS="${CGO_LDFLAGS:--O2 -g} -mmacosx-version-min=12.0" \
      go build -trimpath -tags godbot_mac_capture_native \
      -ldflags "$build_flags -X main.graphicalBundleSignerSHA256=$signer_pin" -o "$stage/godbot" ./cmd/godbot
    node scripts/go-rewrite/macos-computer-bundle.mjs stage --binary "$stage/godbot" --output "$scratch/desktop" --platform darwin-arm64 >/dev/null
    /usr/bin/codesign --force --sign "$graphical_identity" --identifier io.github.renjiegod.godbot.computerhost \
      --timestamp=none -- "$scratch/desktop/Godbot Computer Host.app"
  else
    CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch go build -trimpath -ldflags "$build_flags" -o "$stage/godbot" ./cmd/godbot
  fi
  if [ "$goos" = darwin ] && [ -n "$macos_identity" ]; then
    set -- --force --sign "$macos_identity" --identifier io.github.renjiegod.godbot --timestamp=none
    if [ -n "$macos_keychain" ]; then
      set -- "$@" --keychain "$macos_keychain"
    fi
    /usr/bin/codesign "$@" -- "$stage/godbot"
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
if [ -n "$graphical_identity" ]; then
  printf '%s\n' "$pub" > "$scratch/publisher.pub"
  node scripts/go-rewrite/host-artifact.mjs create --dir "$assets" --version "$version" \
    --publisher-key "$scratch/publisher.pub" --require-macos-signature >/dev/null
  node scripts/go-rewrite/macos-computer-bundle.mjs pack-release --bundle "$scratch/desktop/Godbot Computer Host.app" \
    --candidate "$assets/candidate.json" --go-publisher-key "$scratch/publisher.pub" --platform darwin-arm64 \
    --encoder "$encoder_dir" --encoder-sources "$encoder_sources" --output "$assets" >/dev/null
  companion="godbot-computer-$version-darwin-arm64.tar.gz"
  (cd "$assets" && shasum -a 256 "$companion") > "$assets/COMPUTER-SHA256SUMS"
  go run ./internal/update/signtool sign "$key" "$assets/COMPUTER-SHA256SUMS" > "$assets/COMPUTER-SHA256SUMS.sig"
  node scripts/go-rewrite/macos-computer-bundle.mjs verify-release --release-directory "$assets" \
    --candidate "$assets/candidate.json" --go-publisher-key "$scratch/publisher.pub" --platform darwin-arm64 >/dev/null
fi
mkdir -p "$out"
mv "$assets/"* "$out/"
echo "$out"
