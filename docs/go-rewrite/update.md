# Install, service and self-update (P7)

## Release assets

`scripts/go-rewrite/package-host.sh VERSION OUT_DIR KEY` builds the four platform archives
`godbot-<version>-<os>-<arch>.tar.gz` (darwin and linux, arm64 and amd64). Each archive holds
`godbot`, `LICENSE` and `THIRD_PARTY_NOTICES`. The script writes `SHA256SUMS` over the archives
and `SHA256SUMS.sig`, an ed25519 signature of that file, and copies `install.sh`. The archives are
named differently from the JS package `dsh-godbot-<version>.tgz`, so installed JS versions never
pick them up.

The publisher key is a base64 ed25519 seed made by `go run ./internal/update/signtool keygen FILE`.
The script builds its public key into each binary as
`-X github.com/renjiegod/godbot/internal/update.publisherKeys=<base64>`; several keys may be
listed, separated by commas, to rotate keys. A build without a key refuses every update. The
release key belongs on the release machine next to the macOS signing identity, never in the
repository.

## Install

`install.sh` detects the platform, reads the latest release (or `GODBOT_VERSION`) from the
GitHub API (or `GODBOT_UPDATE_API`), and checks the archive against `SHA256SUMS`. It runs the
binary's `--version` and installs it to `~/.local/bin/godbot` (or `GODBOT_BIN_DIR`) with one
rename. Then it runs `godbot service install`, unless `GODBOT_NO_SERVICE=1`. It needs only `sh`,
`tar`, `awk`, `sed`, and `curl` or `wget`.

## Service

`godbot service install|uninstall|restart|print [--listen 127.0.0.1:3090] [--bin PATH]` manages
the user's service:

- macOS: the launchd agent `~/Library/LaunchAgents/io.github.renjiegod.godbot.plist`, in
  `gui/<uid>`.
- Linux: the systemd user unit `~/.config/systemd/user/io.github.renjiegod.godbot.service`.

The service runs `godbot serve --no-open --listen 127.0.0.1:3090`, logs to
`$GODBOT_HOME/logs/service.log`, and restarts after a failure. It receives only `GODBOT_HOME`,
`HOME`, `PATH`, `LANG`/`LC_*`, `TMPDIR`, `SHELL`, `USER`, `LOGNAME` and `TERM`, never the
installer's other variables.

## Update

`godbot update check|apply [--version V]|rollback|status [--bin PATH] [--prerelease]`:

1. The updater reads `<API>/repos/renjiegod/godbot/releases?per_page=30`. It skips drafts and
   releases without this platform's archive, `SHA256SUMS` and `SHA256SUMS.sig`. Prereleases count
   only when the running version is one, or with `--prerelease`, as in the JS updater.
2. `SHA256SUMS` must carry a valid signature from a built-in key. The archive must match the
   SHA-256 that file lists, and the GitHub `digest` and asset size when the API states them.
3. The archive's single regular file `godbot` goes to `$GODBOT_HOME/versions/<v>/godbot`. It must
   report `godbot <v>`.
4. Activation keeps the binary it replaces as `versions/<old>/godbot`. It copies the new one over
   the fixed path (the running executable, or `--bin`) with one rename, so the path and the macOS
   permissions recorded for it stay the same, and records `versions/state.json`.
5. `rollback` activates the version the last activation replaced.

Exit codes: 0 done, 1 refused or nothing newer, 2 usage or I/O error. A refused release never
touches the fixed path. After `apply` or `rollback`, `godbot service restart` starts the new
binary. Still to come: idle detection (no running turn or terminal for 2 minutes), the
`auto`/`notify`/`off` setting, and automatic rollback after two failed starts. They need the turn
engine (P2) and serve integration.

## Smoke test

`scripts/go-rewrite/fake-release-feed.py PORT DIST...` serves packaged versions the way the
GitHub API does. Paths under `/bad/` serve the same releases with a signature from another key.
`scripts/go-rewrite/smoke-install-update.sh API FROM TO [BAD_API]` then runs these steps under a
fresh `HOME`: install `FROM`, start, check, refuse the wrongly signed feed, apply `TO`, start, roll
back, start, and apply again. The four platforms run as:

```sh
sh scripts/go-rewrite/smoke-install-update.sh http://127.0.0.1:PORT 1.0.0-smoke.1 1.0.0-smoke.2 http://127.0.0.1:PORT/bad                    # darwin/arm64
arch -x86_64 /bin/sh scripts/go-rewrite/smoke-install-update.sh …                                                                         # darwin/amd64 (Rosetta)
docker run --rm --platform linux/arm64 -v "$PWD/scripts/go-rewrite:/smoke:ro" alpine:3.22 sh /smoke/smoke-install-update.sh http://host.docker.internal:PORT …
docker run --rm --platform linux/amd64 -v "$PWD/scripts/go-rewrite:/smoke:ro" alpine:3.22 sh /smoke/smoke-install-update.sh http://host.docker.internal:PORT …
```
