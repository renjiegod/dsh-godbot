# Go Migration Test Fixtures (`P0.6`)

Isolated synthetic data directories and aggregate scale telemetry for the Go standalone host migration (`GO_REWRITE_IMPLEMENTATION_PLAN.md` §P0.6 / §数据迁移), aligned to frozen baseline **`v0.2.71` (`29dc3ddbf1635870fd5a426392dc11914bc5f73d`)**.

## Provenance & Versions

| Directory | Version | Git Commit | `buildId` | Layout & Historical Coverage |
|---|---|---|---|---|
| `v0.1.0/` | `0.1.0` | `71e8cac48c52095dedb8564032b879061bc9ee81` | `49cfc194aa042ce4` | Two-roster cutover baseline (`ds-bot@0.3.8`): `godbot.sqlite3` with `records` only (`teams`/`members`/tasks, zero `board_*` tables), `ds-bot/state.json` (`mainBotId` singular, legacy theme `grok`, legacy color `kimi`, `bot.lab`, pre-settings `rooms`, inline `>2000`-char `room.log`/`exchanges`), `group-logs/`, `group-lines/`, `phone.json` v1, plaintext `secrets.json` v1, `usage.sqlite` `user_version=2`. |
| `v0.2.70/` | `0.2.70` | `4b753ce34356311dd3f53cbf898d92abc34f45fd` | `f4d765c07809a84b` | Previous public release before `0.2.71` (`renjiegod/dsh-godbot`): upgraded `ds-bot/` layout, 16 `board_*` tables + triggers, **encrypted `secrets.json` v2** (`scrypt` + `AES-256-GCM`, passphrase `godbot-fixture-passphrase-v0270`), paired `phone.json` v2 with `pushKeys`, `computer-controller.json`, `inflight.json` interrupted turn + queued inbox, `execution.sqlite` with `execution_restarts`, `sandbox-accounts/`, `browser-profiles/`, `learning/state.json`, `usage.sqlite` & `chat-index.sqlite` v3. |
| `v0.2.71/` | `0.2.71` | `29dc3ddbf1635870fd5a426392dc11914bc5f73d` | `ced9b6230e717053` | Frozen baseline (`renjiegod/godbot`): fresh `team-workspace/` layout, all 32 `state.json` top-level keys (`agents` DSH Agent, `privateArchives`, `sections`, `botGoals`, `works`, `botInbox`, `requests`, `questions`, `closedCards`, `roomBatches`, `scheduleCheckIns`, `secretRequests`, `localAgents`, `im`, `capabilities`), 16 `board_*` tables (`task`/`work`/`draft`/`room` cards, discussions, v1/v2+retired artifacts), `side/`, `btw/`, `avatars/`, `skills/`, `handoff-results/`, `ocr.json`, `ledger/`, `memory/` (team/sections/bots/groups/archive/snapshots/summaries/journal), both `.zstd` and plain `.jsonl` v4 sessions covering all **47** observed event types, forked child session (`parentSession` + `inherited: true`), non-Godbot DSH sessions, `attachments/v1/{objects,file-objects,files}`, `cordis.patch.yml`, `.credentials.yaml`, `storages/{workspace,schedule}.json`. |

All paths inside synthetic fixtures use `/fixtures/godbot-migration/<ver>/...` and synthetic placeholder keys/tokens; no private data from `~/.dsh` is copied. The privacy guard rejects any home directory path (`/Users/<name>`, `/home/<name>`); negative tests use `/Users/fixture-user/…`.

## Credentials

Each version's `dsh/.credentials.yaml` is in the layout its dsh reads (`credentials.mjs`): `@deepseek-ai/dsh-credentials-local` 0.2.2-rc.1 (Godbot 0.1.0) and 0.2.2-rc.5 (0.2.70, 0.2.71) share one `parseCredentialsDocument`. `refs` maps each credential ref to the key itself as a non-empty string — `DEEPSEEK_API_KEY` for the DeepSeek plugin, `FIXTURE_OPENAI_KEY` and `FIXTURE_RESPONSES_KEY` for the two pi-ai providers in `cordis.patch.yml`, each holding a synthetic key that names its provider and version — and `records` holds the `client-connection/browser-session` grant (`{ version: 1, secret: <32-byte base64url> }`).

`verify.mjs` parses it with the equivalent parser and checks that every configured provider's ref resolves to that provider's key. The tests also run every original parser they find: the one inside a global `dsh` install, and each package listed in `GODBOT_DSH_CREDENTIALS_LIBS`, for example

```bash
mkdir /tmp/dsh-rc1 && npm i --prefix /tmp/dsh-rc1 --ignore-scripts @deepseek-ai/dsh-credentials-local@0.2.2-rc.1
GODBOT_DSH_CREDENTIALS_LIBS=/tmp/dsh-rc1/node_modules/@deepseek-ai/dsh-credentials-local node --test test/fixtures/go-migration.test.js
```

## Local Aggregate Scale Report

[`local-scale.json`](local-scale.json) records strictly aggregate counts, byte sizes, SQLite row distributions, and DSH v4 event-type histograms from the baseline `web` profile (`602` v4 sessions = `535` Godbot-referenced + `67` non-Godbot, `122.76 MB`, `0` parse errors; `execution.sqlite` `328.4 MB` / `62,971` events; `godbot.sqlite3` `16` `board_*` tables / `5,321` records).

## Commands

```bash
# Regenerate all three fixtures + manifest.json deterministically
node test/fixtures/go-migration/generate.mjs

# Verify provenance, SHA-256 inventories, privacy rules, cross-references, SQLite/board/zstd/crypto invariants
node test/fixtures/go-migration/verify.mjs

# Run positive + negative unit tests (also executed automatically by `npm test`)
node --test test/fixtures/go-migration.test.js
```
