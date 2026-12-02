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
  listeners. On a read-only host their routes return 503 and browser sessions
  grant no access on either listener. A writable host serves the automation API
  (`/runs`, `/hooks/`) itself, on `--automation-listen` when given, else from the
  first issued grant or webhook on the port it used before
  ([p4-4-schedule.md](p4-4-schedule.md)).

## Writable mode

`godbot serve --writable` (or `--read-only=false`) runs the team in the home
instead of only reading it. Use it on a home Godbot owns: the databases are
opened read-write and migrated (a backup goes to `backups/` first), and the
team, its sessions and its settings change as the team works. Without the flag
the host stays read-only for imported copies: every endpoint outside the frozen
read set answers `bot/read-only`, and `hello`, `state` and the live state carry
the read-only reason.

A writable host (`internal/host`) builds the turn engine (`internal/turns`) and
the built-in agent loop (`internal/agent`) over the home's session store:

- Team state is `state.json` as the JS host kept it, loaded from `team_fields`
  and `entities` and written back with a new `meta.revision` on every change.
  `revision`, `liveKey` and `modelsKey` keep their meaning; `readOnly` is `null`
  (the snapshot's is `false`).
- A home without a Main Bot gets its first one at start, GodBot (Team Lead),
  with no model of its own: it runs on the profile default and its greeting waits
  for a model, as the JS host's bootstrap did.
- Model routes come from the imported `model_config` (`llm-deepseek` is the
  official DeepSeek route, `llm-pi-ai` holds the OpenAI-compatible and Anthropic
  routes). The DeepSeek route's base URL is its `baseURL`, else
  `DEEPSEEK_BASE_URL`, else the official root, as dsh-llm-deepseek reads it. A route's key reference (`apiKeyEnv`, `apiKeyRef`) resolves from the
  environment first, then from `credential_refs` into the vault
  (`internal/secrets`, `GODBOT_VAULT_FILE`, default `<home>/vault.json`, its
  master key in the system keyring or `GODBOT_SECRETS_PASSPHRASE[_FILE]`).
- Interrupted work resumes three seconds after a start (`inflight` in
  `settings`), the way the JS host resumed it.
- The SSE feed publishes `revision` after each save, `live` when work starts,
  stops or calls a tool, `stream` frames (start, text, end) for a Bot's own chat,
  and `chat-timeline` when a chat changes.

Write endpoints (frozen shapes, `contracts/team-channel.json`): `send`,
`stage-image`, `create-bot`, `bot-new-part`, `stop-chat`, `approval-answer`, `answer-question`,
`dismiss-question`, `set-prefs`, `set-main`, `set-flags`, `section-save`,
`provider-key`, `provider-add`, `provider-models-save`, `provider-remove`;
`models`, `efforts`, `thinking`, `providers` and `provider-models` answer from
the live configuration. `schedules`, `schedule-create` and `schedule-delete`, and
the Automation page's `godbot/dispatch` actions, run on the one scheduler
(`internal/schedule`, [p4-4-schedule.md](p4-4-schedule.md)). The work board
(`board-action`, `board-comment`, the live parts of the `board-*` reads) and the
workflow and task actions of `godbot/dispatch` are P4.3 ([board.md](board.md)).
Other write endpoints answer `bot/unavailable` until the step that owns them
lands.

Bots on local agent CLIs (G3, [g3-e2e-map.md](g3-e2e-map.md)): the host finds the
CLIs on its PATH and runs a Bot whose model is `local-…/…` through `internal/cli`.
`update-bot` (name, role, instructions, color, model, effort, `modelOptions`),
`resume`, `local-agents`, `local-agent-refresh`, `local-agent-models` and the
`local-agent-login-*` endpoints (pipe sign-ins and a page terminal) answer, and
`godbot/dispatch` serves the local agents page's account actions
(`provider-accounts`, `provider-account-check`, `provider-usage`) and
`automation.setup.view`. A CLI runs under the minimal environment; with
`GODBOT_TEST=1` the host's `FAKE_*` variables reach it too, for the e2e fixtures.

RPC methods of a running team, with dsh's `{request}` parameter:
`session/prompt` (queue or steer), `session/updateQueue` (edit, remove, steer),
`session/state` (whether a turn runs and what waits, a subset of dsh's) and
`session/events` (a session's committed events, for the e2e driver).

The tools a model-routed Bot is offered are `internal/tools.Set` over the team
(`internal/host/toolset.go`): dsh's built-in tools, the team tools and the Bot
browser, the same 71 names the JS host offered. Of the team tools the host runs
`ask_user`, `list_bots` and the memory tools (`remember`, `forget`, `recall`, with
the frozen memory section in each session's system prompt); the others, and the
host services Godbot runs later (web search, schedules, goals, skills, plugins),
fail with `TOOL_CONTEXT_UNAVAILABLE` when called. Approval cards are
`tools.Approvals`, answered by `approval-answer`; with `GODBOT_TEST=1` the
approval-policy file (`$GODBOT_HOME/test-approval-policy.json`) makes tool calls
ask. Tests pass fixture tools through `host.Config.Tools`.

### The Web shell on a writable host

The embedded shell (`web/`, built into `internal/httpapi/web` by
`npm --prefix web run build`) reads `readOnly` from the team state. While it names
a reason, every conversation keeps the read-only badge. When it is `null`, a Bot's
current chat and a group chat get a composer; an earlier part and an imported DSH
Agent session still read only.

- **Sending.** The composer sends with `send` (`{sessionId, text, images, requestId}`);
  each photo is staged first with `stage-image`. JPEG, PNG, WebP and GIF are accepted.
  A photo over 1.45 MB is scaled down as JPEG, because a team request body is capped
  at 2 MiB. Each conversation keeps its own draft, text and photos, while the window
  is open. Enter sends unless `prefs.enterToSend` is `false`, and Shift+Enter adds a line.
- **While a turn runs.** A message sent then waits in the queue. The queue dock
  (`queue-dock.js`) lists what `session/state` reports and edits, removes or steers a
  row with `session/updateQueue`. Enter on an empty composer steers the queued
  messages (`enter-steer.js`). Stop calls `stop-chat`, or `stop-room-work` in a group.
- **Live view.** `stream` frames draw the reply as it is written. The streamed text
  stays until a `chat` read holds the reply. `chat-timeline`, `revision` and `live`
  read the chat tail and the queue again. The shell's session status follows
  `work.turns`, so the shared activity row shows the Bot at work during a turn.
  After the turn it shows only background work.
- **Cards.** Approval cards in `work.approvals` for the conversation sit above the
  composer and answer with `approval-answer`, using the shared `ApprovalCard` with
  `answerHere`. Question cards use the shared `QuestionDock` (`answer-question`,
  `dismiss-question`).
- **Menus.** `@` lists the other Bots, or a group's members and Everyone
  (`at-menu.js`). A draft that is only `/word` lists Godbot's own commands: `/side` in
  a Bot's chat, `/scheduled-task`, and `/goal` in a group (`command-actions.js`,
  `side-model.js`). The DSH shell's command rows and a CLI Bot's native commands are
  not in this menu.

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
