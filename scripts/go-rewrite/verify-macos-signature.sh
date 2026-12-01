#!/bin/sh
set -eu

if [ "$#" -ne 1 ]; then
  echo "Usage: verify-macos-signature.sh PATH_TO_GODBOT" >&2
  exit 2
fi

script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
expected=$(cat "$script_dir/../../docs/go-rewrite/macos-signer.sha256")
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT

/usr/bin/codesign --verify --strict --all-architectures '-R=identifier "io.github.renjiegod.godbot"' -- "$1"
/usr/bin/codesign --display --extract-certificates="$scratch/leaf" -- "$1"
if [ ! -s "$scratch/leaf0" ]; then
  echo "Signature contains no leaf certificate" >&2
  exit 1
fi
actual=$(/usr/bin/shasum -a 256 "$scratch/leaf0" | cut -d ' ' -f 1)
if [ "$actual" != "$expected" ]; then
  echo "Godbot signing certificate mismatch" >&2
  exit 1
fi
echo "Godbot signing certificate verified: $actual"
