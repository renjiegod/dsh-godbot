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
