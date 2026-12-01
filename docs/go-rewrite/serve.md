# Standalone read-only host

With Go 1.26.11 or later, build with `go build -o ./godbot ./cmd/godbot`. After importing a snapshot,
start the local host with `GODBOT_HOME=/path/to/imported-home ./godbot serve --no-open`.
The default home is `~/.godbot`. The default address is `127.0.0.1:0`, which
lets the kernel assign a free port. Use `--listen` to choose a loopback port.
The process holds the home lock until it exits. SIGTERM cancels outstanding
requests and gives the listeners up to five seconds to shut down.

Open the one-time login URL printed on stdout. The redirect exchanges the
token for an HttpOnly, SameSite=Strict browser cookie and removes the token
from the address. The server checks the request host and accepts browser POSTs
with its own Origin.

- `POST /api/godbot/team` takes `{ "endpoint": "...", "payload": {} }`.
- `POST /api/godbot/rpc/<method>` takes an object. The snapshot and
  `godbotTeam/call` methods use the same service and repository as the team API.
- `GET /api/godbot/team/feed` starts with `hello` and sends SSE keepalives and
  live invalidations. A later phone listener can use the same team service
  and event hub with a device caller.
- `internal/httpapi/web/` is embedded in the binary. `/api/godbot/session`
  returns 204 for a signed-in browser.
- `--automation-listen` and `--share-listen` reserve independent loopback
  listeners. In P1 their routes return 503 and browser sessions grant no
  access on either listener.

## Replaying frozen JS receipts

`node scripts/go-rewrite/smoke-serve.mjs ./godbot` opens a fresh home and checks
the login, routes, independent ports, event stream and shutdown against a
running process.

`scripts/go-rewrite/replay-read-cases.mjs` reads a JS capture from a local file
and replays its requests in the same state through a signed-in Go process.
Pass `--binary`, `--home`, `--samples` and `--report`. Use a separate run for
each recorded host and state of the data. The reports contain paths and kinds
of differences, status and error codes, and SHA-256 receipts. Keep source
captures that contain actual history or filesystem names outside the repository.

The comparison preserves the complete response and HTTP status apart from
error prose and device/inode/mtime in file versions. `--process-identities`
also compares the scope and shape of the independent UUIDv4 identities issued
to notices and live state. It checks that an identity stays consistent across
endpoints, retains the live counter, and validates the read-only notice.
Use the same labeled binary version and matching provider configuration.
Fixtures can opt into a fixed clock and loopback services with
`--test-env`.

Match the runtime state as well as the stored data. An unmounted browser or
computer provider, a cold workspace-change recorder and an unavailable
installer have their respective idle or refused replies. The Go host exposes
the durable catalog and proof of earlier tool calls. Live recording, screen
capture, native CLI drivers and installation are provided by later runtimes.

## Phone link (P5)

`internal/link` is the computer's end of the phone link and `pkg/linkproto` its wire
format: relay hello and matching, Noise IK (`flynn/noise`, prologue
`DS-BOT-LINK\0v=1\0connection=…\0host=…\0client=…`), `DSBF` fragments over 48 KiB up
to 4 MiB, relay counters per direction, the RPC envelope, reconnect with backoff
(1 s to 60 s, jittered), a 75 s silence watchdog and the relay's send pacing (512 frames
and 8 MiB a second per socket). It follows `src/link/host.ts` and
`core/phone.js`; godbot-server `docs/protocol.md` is the specification.

- **Identity.** The link reads the `phone` row of `godbot.db`'s `settings` table, which
  `godbot migrate` copies verbatim from `phone.json`. The identity key, relay token,
  paired phones and push keys are used as they are, so a phone paired with the JS host
  connects without pairing again. A new identity is made only when the stored one is
  missing or broken, which also forgets its phones (as `phone.js` does). A home without
  `godbot.db` gets one with the embedded schema on the first save.
- **Read-only hosts.** While the host is read-only (every Go host until it can write the
  team) the link stays off and `state.phone.error` says why: the JS host the phones
  were paired with still runs them, and two hosts with one identity push each other off
  the relay. `phone-*` endpoints answer `bot/read-only`.
- **`--phone-relay ws(s)://HOST[/v1/link]`** runs the link of a read-only host against
  that relay instead of the stored one, for verification copies and development. The
  settings page's `phone-set`, `phone-pair`, `phone-pair-cancel` and `phone-remove` then
  work and save to the home. Never point a copy of real data at the relay its phones
  use.
- **Calls.** A phone's `bot` RPC runs a team endpoint as `PhoneOwner` (`phone-*` is
  refused, a `state` request rides along when the team moved). `push.key` keeps the
  phone's push key. At most 16 tunnels and 32 calls a tunnel; a phone more than 64
  events behind is dropped and reads the team again.
- **Mobile API.** `hello` reports `plugin.name: "dsh-godbot"`, `api` 1, the 41 frozen
  capabilities plus `rpc`, `boot` and the notice `seq`. `notices` keeps the last 200 in
  memory with the `boot`/`since` cursor. Feed events reach phones over the link while a
  phone is ready. Notices of kind approval, question, view, message and done are sealed
  (ChaCha20-Poly1305, AAD = the host's device id) for paired phones that are away and
  sent as `push.send`.
- **`GODBOT_TEST=1`** adds the `test-notice` endpoint (signed-in browser only): it
  records a notice as a running turn will, for the link's feed and push tests.

Checks:

```sh
go test -race ./pkg/linkproto ./internal/link      # protocol.md §3 vectors, TypeScript transcripts, fake relay
node scripts/go-rewrite/link-vectors.mjs --check    # the vectors still match src/host/team-runtime/mobile-link.js
# godbot-server: "Go host vs TS phone" over the real relay binary
cd ../godbot-server/test/interop && GODBOT_GO_SRC=/path/to/godbot npm test
# A phone paired with the JS host reaches the migrated Go host (isolated copy, local relay)
node scripts/go-rewrite/link-migrated-phone.mjs --binary ./godbot --relay ../godbot-server/bin/godbot-relay \
  --source-dsh MIGRATION/source/dsh --phone-json COPY_OF/phone.json --out EVIDENCE_DIR
```
