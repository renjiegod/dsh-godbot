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
# GODBOT_MACOS_SIGN_P12 and GODBOT_MACOS_SIGN_P12_PASSWORD_FILE supply CLI credentials.
# The arm64 Computer Host companion uses its own PKCS#12 bundle and password file
# along with the audited encoder files. See docs/go-rewrite/macos-computer-bundle.md.
set -eu
[ $# -eq 3 ] || { echo "usage: $0 VERSION OUT_DIR PUBLISHER_KEY_FILE" >&2; exit 2; }
version=$1 out=$2 key=$3
cd "$(git rev-parse --show-toplevel)"
jobs=${GODBOT_HOST_PACKAGE_JOBS:-2}
case "$jobs" in
  1|2|3|4) ;;
  *) echo 'GODBOT_HOST_PACKAGE_JOBS must be between 1 and 4.' >&2; exit 2 ;;
esac
macos_identity=${GODBOT_MACOS_SIGN_IDENTITY:-}
cli_p12=
cli_password_file=
graphical_p12=
graphical_password_file=
if [ -n "$macos_identity" ]; then
  if [ "$(uname -s)" != Darwin ]; then
    echo 'Signing the macOS releases needs a macOS build machine.' >&2
    exit 1
  fi
  cli_p12=${GODBOT_MACOS_SIGN_P12:-}
  cli_password_file=${GODBOT_MACOS_SIGN_P12_PASSWORD_FILE:-}
  graphical_p12=${GODBOT_MACOS_GRAPHICAL_SIGN_P12:-}
  graphical_password_file=${GODBOT_MACOS_GRAPHICAL_SIGN_P12_PASSWORD_FILE:-}
  if [ ! -r "$cli_p12" ] || [ ! -r "$cli_password_file" ]; then
    echo 'Mac CLI signing requires GODBOT_MACOS_SIGN_P12 and GODBOT_MACOS_SIGN_P12_PASSWORD_FILE.' >&2
    exit 1
  fi
  if ! macos_signer=$(command -v "${GODBOT_MACOS_RCODESIGN:-rcodesign}") ||
      [ "$(env -i "$macos_signer" --version)" != 'apple-codesign 0.29.0' ]; then
    echo 'Mac release signing requires rcodesign 0.29.0 on PATH or at GODBOT_MACOS_RCODESIGN.' >&2
    exit 1
  fi
fi
encoder_dir=${GODBOT_MACOS_ENCODER_DIR:-}
encoder_sources=${GODBOT_MACOS_ENCODER_SOURCES:-}
if [ -n "$graphical_p12$graphical_password_file$encoder_dir$encoder_sources${GODBOT_MACOS_GRAPHICAL_SIGN_IDENTITY:-}" ]; then
  if [ ! -r "$graphical_p12" ] || [ ! -r "$graphical_password_file" ] ||
      [ ! -d "$encoder_dir" ] || [ ! -d "$encoder_sources" ]; then
    echo 'The macOS Computer Host requires GODBOT_MACOS_GRAPHICAL_SIGN_P12, GODBOT_MACOS_GRAPHICAL_SIGN_P12_PASSWORD_FILE and both audited encoder directories.' >&2
    exit 1
  fi
fi
pub=$(go run ./internal/update/signtool public "$key")
rev=$(git rev-parse HEAD)
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
if [ -n "$macos_identity" ]; then
  : > "$scratch/rcodesign.toml"
fi
sign_macos() {
  signing_bundle=$1 signing_password_file=$2
  shift 2
  # Isolate the signer from the release environment and user-level signer configuration.
  env -i "$macos_signer" --config-file "$scratch/rcodesign.toml" sign --timestamp-url none \
    --p12-file "$signing_bundle" --p12-password-file "$signing_password_file" "$@"
}
assets="$scratch/assets"
mkdir -p "$assets"
package_platform() {
  platform=$1
  started=$(date +%s)
  echo "Packaging $platform" >&2
  goos=${platform%/*} goarch=${platform#*/}
  stage="$scratch/$goos-$goarch"
  mkdir "$stage"
  build_flags="-X main.version=$version -X github.com/renjiegod/godbot/internal/app.revision=$rev -X github.com/renjiegod/godbot/internal/update.publisherKeys=$pub"
  if [ "$platform" = darwin/arm64 ] && [ -n "$graphical_p12" ]; then
    signer_pin=$(cat docs/go-rewrite/macos-graphical-signer.sha256)
    # Keep the CLI minimum OS even though the bundled graphical entry requires 14.2.
    CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 MACOSX_DEPLOYMENT_TARGET=12.0 \
      CGO_CFLAGS="${CGO_CFLAGS:--O2 -g} -mmacosx-version-min=12.0 -Werror=unguarded-availability-new" \
      CGO_LDFLAGS="${CGO_LDFLAGS:--O2 -g} -mmacosx-version-min=12.0" \
      go build -trimpath -tags godbot_mac_capture_native \
      -ldflags "$build_flags -X main.graphicalBundleSignerSHA256=$signer_pin" -o "$stage/godbot" ./cmd/godbot
    node scripts/go-rewrite/macos-computer-bundle.mjs stage --binary "$stage/godbot" --output "$scratch/desktop" --platform darwin-arm64 >/dev/null
    sign_macos "$graphical_p12" "$graphical_password_file" --shallow "$scratch/desktop/Godbot Computer Host.app"
  else
    CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch go build -trimpath -ldflags "$build_flags" -o "$stage/godbot" ./cmd/godbot
  fi
  if [ "$goos" = darwin ] && [ -n "$macos_identity" ]; then
    sign_macos "$cli_p12" "$cli_password_file" --binary-identifier io.github.renjiegod.godbot "$stage/godbot"
    sh scripts/go-rewrite/verify-macos-signature.sh "$stage/godbot"
  fi
  cp LICENSE THIRD_PARTY_NOTICES "$stage/"
  # No extended attributes or Mac metadata: GNU tar warns about macOS provenance headers.
  if tar --version 2>/dev/null | grep -q bsdtar; then plain="--no-xattrs --no-mac-metadata --no-acls"; else plain=""; fi
  # shellcheck disable=SC2086
  COPYFILE_DISABLE=1 tar $plain -C "$stage" -czf "$assets/godbot-$version-$goos-$goarch.tar.gz" godbot LICENSE THIRD_PARTY_NOTICES
  echo "Packaged $platform in $(($(date +%s) - started))s" >&2
}

# Each worker owns its staging directory. Wait for every started worker before
# signing the checksum list or cleaning up staging, including on interruption.
pids=
active=0
interrupted=0
trap 'interrupted=130' INT
trap 'interrupted=143' TERM
wait_for_platforms() {
  failed=0
  for worker in $pids; do
    pid=${worker%%:*}
    if ! wait "$pid"; then
      if [ "$interrupted" -ne 0 ]; then
        trap '' INT TERM
        wait "$pid" || :
      else
        echo "Packaging ${worker#*:} failed" >&2
      fi
      failed=1
    fi
  done
  [ "$interrupted" -eq 0 ] || exit "$interrupted"
  [ "$failed" -eq 0 ] || exit 1
  pids=
  active=0
}
for platform in darwin/arm64 linux/amd64 darwin/amd64 linux/arm64; do
  [ "$interrupted" -eq 0 ] || break
  package_platform "$platform" &
  pids="$pids $!:$platform"
  active=$((active + 1))
  if [ "$active" -eq "$jobs" ]; then
    wait_for_platforms
  fi
done
wait_for_platforms
trap 'exit 130' INT
trap 'exit 143' TERM
[ "$interrupted" -eq 0 ] || exit "$interrupted"
(cd "$assets" && for f in godbot-"$version"-*.tar.gz; do printf '%s  %s\n' "$(shasum -a 256 "$f" | awk '{print $1}')" "$f"; done) > "$assets/SHA256SUMS"
go run ./internal/update/signtool sign "$key" "$assets/SHA256SUMS" > "$assets/SHA256SUMS.sig"
cp scripts/go-rewrite/install.sh "$assets/install.sh"
if [ -n "$graphical_p12" ]; then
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
