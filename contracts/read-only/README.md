# Read-only JS reference for G1

G1 checks the Go host against the 61 endpoints a read-only Godbot host answers (`READS`
in `src/host/team-runtime/core/channel.js`). The 47 recorded release cases in
`contracts/golden/release-v0.2.71` call 41 of them. This directory holds JS answers for
the other 20, recorded from the frozen 0.2.71 package, and the tool that records them
again or compares a fresh run with them.

| File | Content |
| --- | --- |
| `reference-v0.2.71.json` | Each sample: endpoint, kind (`data`, `empty` or `refused`), host, request payload, and the HTTP status and body of `POST /api/godbot/team`. Also the outbound receipts of the run. |
| `coverage-v0.2.71.json` | For each of the 61 read-only endpoints: the release cases that call it and the reference samples that answer it. `missing` must stay empty. |

## Coverage

Coverage counts an endpoint when a release case in the golden calls it with an answer.
The calls can come over the Web route, the typert call or the phone link's `bot` RPC.
41 endpoints are in the release golden and 20 are in this reference. No endpoint is in
neither. The 20 match `readOnlyWithoutCapture` in the wire coverage of the integration
tree (f058851).

| Endpoint | Samples |
| --- | --- |
| `avatar` | a Bot's photo; a Bot with none; unknown Bot `bot/not-found` |
| `avatar-library` | one imported photo; empty library; offset past the end |
| `browser-result` | unknown read on a host with Bot browsers; `bot/browser-off` |
| `browser-wait` | idle poll (20 s long poll, no requests); missing `clientId` `bot/invalid`; `bot/browser-off` |
| `changes-check` | a group turn's change review available; unknown `false` |
| `changes-summary` | the turn's files; unknown `bot/refused` |
| `changes-diff` | the file's hunks; index out of range and unknown `bot/refused` |
| `computer-shot` | `null` with computer use off |
| `dsh-update-install` | install started (`phase: installing`, `verified: 0.2.2-rc.6`); nothing offered before a check `bot/refused` |
| `exchange-text` | a long Bot-to-Bot request by pair, and with the pair reversed; the id alone `bot/stale`; unknown `bot/stale` |
| `file-download` | a presented file, whole and as a chunk; another session's seq `bot/not-found`; missing file and bad offset `bot/invalid`; unknown session |
| `file-text` | the long request's stored file; no file `bot/invalid`; unreadable `bot/unavailable` |
| `group-rows-many` | four ranges of a group with a file-changing turn; unknown group; no ranges |
| `image` | a chat photo, full and preview; unknown attachment and session `bot/not-found` |
| `markdown-image` | a workspace PNG; `unchanged` for a known revision; missing file; `https:` scheme `bot/invalid`; outside the workspace `bot/forbidden`; no path; unknown session |
| `provider-models` | models of a custom Messages endpoint; no endpoint `bot/invalid` |
| `repo-stars` | the star count from GitHub; `null` when GitHub fails |
| `secret-store` | plaintext; encrypted; locked after a restart; unlocked |
| `secret-unlock` | the right passphrase; a wrong one; one too short `bot/refused` |
| `thinking` | a turn's measured thinking; a turn without reasoning `{}`; unknown session or no turn `null` |

`computer-shot` has no data sample. A screen capture needs the OS's screen recording
permission on the machine that runs the capture, so it belongs to the G6 remote
computer acceptance. `browser-wait` and `browser-result` get requests only from a
desktop window reading a page. The reference records their idle and refused answers.

## The run

`scripts/go-rewrite/read-only-reference.mjs` starts two isolated hosts with the e2e
driver (`test/e2e/host.mjs`). Each host gets its own DSH home, profile and git
workspace, a fixture Messages model and the 0.2.71 archive. The first host builds a
small team. Reader has a photo, thinks before one answer, receives a photo, shows a
workspace image, presents a file and sends Writer a long request. Reader and Writer
share a group in which Reader changes a file. Then the first host encrypts its secrets
and restarts locked. The second host turns on Bot browsers, as the desktop window does.

Some endpoints would reach outside the host. Those calls go to seams in
`test/go-rewrite/read-only/seams.mjs`, and each exchange is recorded under `receipts`.

- `repo-stars` reads `api.github.com` directly. The hosts run with an `HTTPS_PROXY` that
  answers that host itself, over TLS with a throwaway CA trusted through
  `NODE_EXTRA_CA_CERTS`. The proxy refuses every other destination. Without it, the
  default test host fetched the real repository.
- `dsh-update-install` runs `npm install -g`. `GODBOT_UPDATE_API` points at a
  GitHub-shaped feed that offers no newer Godbot but declares a newer verified DSH. The
  `npm` first on the host's controlled `PATH` records the install instead of running it:
  `install -g @deepseek-ai/dsh@0.2.2-rc.6`.
- `thinking` needs a reasoning stream. The run's own fixture model streams `thinking`
  blocks.

The scenario checks every answer as it records it. A run that misses the state it meant
to sample fails, and nothing is recorded.

```sh
ARCHIVE=dsh-godbot-0.2.71.tgz   # sha256 5ed57079f0c5328b0e7d75c69b93bcff893cba453d2d3f93ed05610c639421b0
node scripts/go-rewrite/read-only-reference.mjs --artifact "$ARCHIVE" --compare contracts/read-only --report-dir "$EVIDENCE"
node scripts/go-rewrite/read-only-reference.mjs --artifact "$ARCHIVE" --record contracts/read-only
node --test test/go-rewrite/read-only.test.js     # offline: coverage, comparison negatives, seams
```

`--compare` exits 1 and writes `differences.json` when anything differs, and exits 2 when
the run cannot complete. It refuses an archive other than the recorded one. The run needs
the locked Node, pnpm and DSH 0.2.2-rc.5, Chromium for Playwright, git and openssl. It
takes about a minute.

## Comparison

Samples first pass through the golden normalizer (`test/e2e/golden.mjs`). It aliases
generated IDs, ports and temporary paths, masks secrets and clocks, and ranks revisions.
After that, every field of each sample must match: endpoint, kind, host, request, HTTP
status and the whole body, including refusal codes. The outbound receipts are compared
as sets, because background update checks poll the feed and DSH asks npm for its prefix
a timing-dependent number of times.

Three values change between correct runs and keep only their type. Repeated runs found
them, and their first differences are kept in the evidence.

- `thinking.measured`: `ms`, measured from the stream.
- `group-rows-many.ranges`: each row's `duration`.
- `file-download.presented-chunk`: the file `version` keeps its size and masks device,
  inode and mtime.

A value that is not plausible for its type, such as `ms: 0`, stays as it is and fails
the comparison.

## The same data for the Go host

`--export DIR` saves the first host's data after its last sample (the host stopped):
the parts of its dsh home that `godbot migrate snapshot` reads, the installed package
metadata, the work folder the Bots used (`work/`), `paths.json` with the capture host's
root, DSH home and work folder, and `samples-raw.json`, the first host's samples with
their real IDs and paths. A Go host that imports the export (`godbot migrate snapshot
--dsh-home DIR/dsh`, then `import`) answers the same requests, and its answers normalize
with the same aliases once `paths.json`'s paths are registered. The secrets file of the
export is encrypted with the synthetic passphrase `reference-passphrase-0271`.
