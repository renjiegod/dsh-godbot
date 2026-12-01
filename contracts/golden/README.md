# Release e2e golden

The reference is the published Godbot 0.2.71 archive built from
29dc3ddbf1635870fd5a426392dc11914bc5f73d. The 47 scenarios come from
`test/e2e/suites.mjs`. The corpus index records the archive and browser identities,
the local relay build, and the digest and observation counts of each case.
The release baseline files contain 12,202 observations.

`test/e2e/host.mjs` defines the driver boundary. The JS adapter owns the isolated
DSH profile, artifact installation, fixture workspace, browser session and process
lifecycle. A driver can supply the same fixture and transport methods for a
standalone Host. The scenario assertions run in both recording and replay.

The recorder observes the isolated browser and scripted HTTP/RPC exchanges, an
authenticated SSE connection, decoded phone RPC and notifications, CLI/MCP
exchanges, the local release server and the Messages fixture. Each case keeps
request and response envelopes and failed exchanges. The 0.1.0 part of E12 uses
the old RPC surface, and SSE starts when the current package is installed. Model
entries retain message order, tool use and input. They omit the system prompt,
request credentials and tool descriptions. The dataset comes from fixture
profiles, including the upgrade and remote computer scenarios.

The tape assigns aliases to generated IDs, ports and fixture paths, removes
credentials and normalizes clocks and revision/sequence values. Replay reruns
the original scenarios on fresh hosts. It compares signed-in and refused
transactions, stable request payloads and response types, per-session deliveries
and complete streamed text, and primary model messages and tool inputs.
Explicit reads also compare phone API negotiation and advertised capabilities,
Bot and room rosters, active conversation ownership, and persisted history text
and its turn associations. Generated turn and tool identities are compared by
their relationships within a history. Explicit reads keep their order within
each host, transport and endpoint. Consecutive identical roster reads and
startup snapshots can coalesce. The first embedded runtime probe directly
before a settled roster read verifies readiness. Its paired state response
supplies the roster values.
The comparison retains refusal codes and the order of replies and tool calls
within a conversation. Polling and background invalidation frames are kept in the
tape. Revision and notice cursors are checked for monotonic order within a feed
connection. Each host and transport must deliver observed chat-timeline
invalidations, including an invalidation for each observed conversation whose
nonempty history the scenario explicitly read. Several notifications for a
conversation can coalesce, and extra notifications are allowed. Model comparison drops setup greetings, empty handoff notes,
schedule edit advisories and auxiliary title, memory and skill prompts. The E5
crash replay compares the marked idempotency turn, whose model call count is
also asserted by the case.

The original assertion is authoritative for a reply that can race a feed
disconnect or a scheduled notification. The comparison accounts for those
specific replies in UPDATE, WORK-BOARD-LIFECYCLE, WORKSPACE-CAPABILITIES,
CONVERSATION-SCHEDULES, BOT-CONVERSATION-REFERENCE and BOT-DELIVERY-INBOX. The settings-only E13
case can produce identical greeting events from different disposable agents. Each tape retains the observed replies and their
transport order. E8 records backup, restore and rollback CLI receipts, and
compares the archive result in the restored workspace. Login input is masked.
The terminal capture retains byte counts, submission and outcome.

The update fixture produces new archives from the frozen candidate. Replay
compares release tags and package versions, and checks that each manifest
digest and size match the served bytes within that run. Fresh captures also
check the generated local install against the digest and package identity
observed before installation. Older tapes retain the generated filename and
install receipt. In-place application and deferral for a moved package both
qualify after the scenario verifies the actual running build.

Run the same archived candidate and previous package through both passes on an
Apple silicon Mac with the locked Node, pnpm and DSH versions, Chromium, a locally
built relay, and legacy commit 71e8cac available in Git. Set `CANDIDATE`,
`PREVIOUS`, `GODBOT_RELAY_BIN` and `EVIDENCE` before running these commands.

```sh
export GODBOT_RELAY_BIN
npm run test:e2e -- --suite release --strict --artifact "$CANDIDATE" \
  --previous "$PREVIOUS" --report-dir "$EVIDENCE/record" \
  --record-golden "$EVIDENCE/golden"
npm run test:e2e -- --suite release --strict --artifact "$CANDIDATE" \
  --previous "$PREVIOUS" --report-dir "$EVIDENCE/replay" \
  --replay-golden contracts/golden/release-v0.2.71
```

Each attempt keeps `trace.json.gz` in its report directory. A replay mismatch also
writes `golden-diff.json`. Retries keep earlier reports and traces. Read a fixture
with `gzip -dc contracts/golden/release-v0.2.71/E0.json.gz | jq .`.
