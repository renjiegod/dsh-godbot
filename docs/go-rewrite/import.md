# Import and store (P1.3, P1.4)

`godbot migrate` imports one dsh profile's Godbot data into a Go Godbot home. The
source is never written: it is cloned first, and every later step reads only the clone.

```sh
godbot migrate discover                                  # profiles, versions, sizes, whether the JS host runs
godbot migrate snapshot --out MIGRATION [--allow-running]
godbot migrate import   --migration MIGRATION --home HOME (--runtime-vault | --vault-file FILE | --keychain SERVICE)
godbot migrate verify   --migration MIGRATION --home HOME (--runtime-vault | --vault-file FILE | --keychain SERVICE) [--seed N]
godbot migrate check    --migration MIGRATION --home HOME [--seed N]   # import + verify, secret values discarded
godbot migrate preview  --out NEW_DIRECTORY --dsh-home DSH_HOME --share-home SHARE_HOME [--profile web]
```

Use `--runtime-vault` when the imported home will run Godbot. It stores secrets
in the encrypted `<home>/vault.json` and uses the same keyring and passphrase
settings as `godbot serve`. `GODBOT_VAULT_FILE` can set the same alternate path
for both commands. Choose `check` for an isolated dry run with secret values
discarded.

Reports are JSON with no secret values or message text. Exit codes: 0 done, 1 blocking
findings, 2 usage or I/O error.

## Snapshot

`MIGRATION/source/dsh/…` mirrors the dsh home, and `MIGRATION/manifest.json` lists each
file with its SHA-256. On APFS each file is a copy-on-write clone. The snapshot takes:

- `godbot/<profile>/`, except the host lock database, SQLite `-shm`/`-journal` files,
  `state.lock`, and the team directory's `workspace/`, `logs/` and `chat-index.sqlite`.
- every `sessions/**/session.v4.jsonl[.zstd]`, `attachments/v1/`,
  `storages/{workspace,schedule}.json`, `.credentials.yaml`,
  `profiles/<profile>/cordis.patch.yml` and the installed `dsh-godbot/package.json`.

Copies are made `0600` whatever the source's mode (a clone keeps a read-only mode, and
a read-only copy cannot be folded). Each copied database gets its WAL checkpointed
into the copy completely (no busy readers, every frame), is switched to a rollback
journal (header bytes 18–19 = 1) and must pass `quick_check`; only then is its `-wal`
removed. Any failed step fails the snapshot: a WAL holds committed rows. Imports and
verify read snapshot databases with `immutable=1`, so they never create sidecars.
Every run also checks the other direction: anything under `source/` that the manifest
does not list (a file, link or other entry, wherever the import would walk) stops it as
a changed snapshot. Sidecars that appear anyway may be absent or empty; a `-wal` with content, or a
folded database still in WAL mode (a snapshot taken before this rule, which may have
dropped its WAL commits), stops the import as a changed snapshot: take a new one. The team directory may be `team-workspace/` (0.2.71) or `ds-bot/` (0.1.0
through 0.2.70).

## Bridge readouts (P7)

The JS bridge can export the installed workspace's client view before the host
stops. From the authenticated profile browser, POST
`{"endpoint":"migration-readings","payload":{}}` to `/api/godbot/team`. The
bridge waits for the call's reads to finish and returns only their count and
capture time. If turns, background work, or native terminals are active, or the
team or board revision changes during collection, it asks for a fresh export.
Only the profile browser can initiate this operation.

The export is written atomically as a private `migration-readings.json` in the
team directory. It contains chat and board content. Keep it with the protected
source data. Stop the JS host, snapshot normally, and run `migrate verify` or
`migrate check` against a staged Go home. The snapshot hashes the export in its
manifest. The Go home does not import it as a setting or copy it to the new
workspace.

Verification reads the team, each page of each Bot conversation part and group
chat, all visible board phases and card details, schedules, memory scopes, and
per-Bot usage through the Go team service with writes disabled. It follows each
host's own cursors. A missing or malformed required bridge export, an unreadable
endpoint or different IDs, membership, messages, schedules, memory entries or
board cards produces a blocking code. Differences in the remaining projected
fields are counted as warnings. Reports carry endpoint names, counts and fixed
codes. A pre-bridge source without an export has `bridgeReadings: 0` and still
receives the structural verification. `MIGRATE-TO-GO` also feeds the isolated
0.3.x profile produced during the case into the interruption test. It compares
each resumed import with a straight import and verifies the captured readouts.

### Read-only preview

The 0.3.x bridge's About page offers **Export migration readings**. To enable
**Prepare read-only preview**, configure the JS host with the absolute path to
an operator-verified Go candidate in `GODBOT_MIGRATION_PREVIEW_BIN` and its
SHA-256 in `GODBOT_MIGRATION_PREVIEW_SHA256`. These settings are for the local
preview of an already provisioned candidate. The source host copies and checks
the candidate bytes before executing the private copy.

The preview automatically exports current readings and takes a new snapshot.
After the staged import passes both structural verification and the bridge
comparison, the Go candidate opens a one-time login on its own loopback port.
It serves the staged copy with writes disabled and provider values discarded.
The original JS workbench continues to serve the active profile. **Close
preview** or stopping the JS host closes the process and removes its temporary
copy.

For a manual preview, use the verified candidate's `migrate preview` command
with an existing source export and absolute source paths. The preview retains
its snapshot and staged home under the specified new directory when it exits.
Stopping or starting installed user services, pausing the live scheduler, phone
and remote-computer handoff, atomic cutover, and rollback are later migration
steps.

## Where things go

| Source | Home | Notes |
| --- | --- | --- |
| `state.json` | `godbot.db`: `entities` (one row per ID of `bots`, `rooms`, `agents`, `works`, `requests`, `botInbox`, `questions`, `views`, `botGoals`, `closedCards`, `roomBatches`, `exchangeTurns`, `scheduleCheckIns`, `secretRequests`, `localAgents`, `capabilities`, … in source order) and `team_fields` (every other field verbatim, including unknown ones and empty keyed fields) | `meta.revision` continues from the source. `ReadTx.Team()` rebuilds the whole object. |
| `godbot.sqlite3` `records`, `board_*` | `godbot.db`, same tables | 0.2.71 schemas (`internal/store/schema/0002_js_v0.2.71.sql`); rows are copied over the shared columns with triggers suspended. |
| `usage.sqlite` `calls`, `marks`, `owners`, `kinds` | `godbot.db`, same tables | Older `marks` without `listed` import with it `NULL`. |
| `execution.sqlite` | `history.db`, same tables | |
| `*.json` in the profile and team directories (provider-accounts, provider-usage, sandbox-settings, computer-controller, phone, update-settings, inflight, ocr, …) | `settings` by file name | Verbatim. `secrets.json`: an encrypted envelope stays as it is; a plaintext one has each `value` moved to the vault (`godbot-secret:<name>`) and replaced by `vaultItem`. |
| Sandbox accounts | `settings.locations` | Path only: the accounts stay in place. |
| Session logs | `sessions` (header verbatim, parent, counts, source SHA-256, `reason`, dsh `archived` flag) and `session_events` (each line verbatim, by `(session_id, seq)`) | The team's sessions, with their `reason`. `ref`: the frozen JS `sessionRefs(state)` (Bots and their parts, groups with their member sessions and parts, private archives, the DSH Agent). `archivedCLI`: sessions Godbot still binds to a native CLI session (`state.localAgents.sessions`) that dsh lists in `storages/workspace.json` `global.archivedSessionIds`. `exchangeTurns`: sessions keyed in `state.exchangeTurns`, Godbot's index of the Bot-to-Bot turns inside a session. `descendant`: subagents and forks of any of these, through `parentSession`. Only these structured fields decide; a session ID inside message text, tool output or any other value is a mention. A session that is only archived in dsh is dsh's. Other logs are parsed and counted but not imported. The report counts logged sessions that `state.json`'s text mentions and the rule leaves out (`sessionsMentionedOnly`), as a diagnostic. |
| `attachments/v1/` | `files/`, same layout; `files` table | SHA-256 per file. |
| Team subdirectories (`memory`, `ledger`, `learning`, `browser-profiles`, `side`, `btw`, `avatars`, `skills`, `handoff-results`, `im`, `group-logs`, …) | `HOME/<same name>/`; `copied_files` table | Byte for byte. |
| `storages/workspace.json`, `schedule.json` | `dsh_storages` | Verbatim. |
| `cordis.patch.yml` sections `llm-deepseek`, `llm-pi-ai`, `agent-default-model`, `permission`, `approval`, `sandbox-policy` | `model_config` (as JSON) | |
| `.credentials.yaml` refs and records | vault items `godbot-credential:<ref>`, `godbot-credential-record:<key>`; `credential_refs` names them | Values never reach the database or a report. |

The team's work folder and Bot work folders keep their absolute paths
(`meta.teamWorkFolder`).

## Resume and repeat

A home is the import of one snapshot. Before the first step the import stores the
SHA-256 of the snapshot's `manifest.json` in `meta.sourceManifest`, so every checkpoint
in the home is about that snapshot. Before anything is written (the home, a schema
migration or backup, the vault), in this order:

1. The snapshot's files are rehashed against the manifest; a changed or missing file
   stops the run (`ErrSnapshotChanged`) before the home is even created.
2. An existing home is checked read-only: it must be bound to this snapshot, or be an
   empty directory, or hold only an unbound database the import created and left
   empty. Anything else (another snapshot, data that names no snapshot, a directory
   with other content) stops the run (`ErrOtherSource`). The check reads the main
   file with `immutable=1`; when a killed run left a `-wal`, it reads a clone of the
   database and its WAL, so not even the `-shm` index is touched.
3. The run takes `import.lock` in the home (`flock`, dropped by the kernel when the
   process ends, killed or not). A second import of the same home stops with
   `ErrHomeBusy`. Under the lock the binding is checked again.

All three exit 2 with a message naming both snapshots' digests; use a new `--home`.
`verify` runs the same read-only binding check before it opens the home and reports
a mismatch as blocking without opening it. A resumed import must use the vault of the
first run: verify reports credentials missing from another vault as blocking.

Every step records itself in `import_steps` when it finishes. A rerun skips the finished
steps. Sessions are written one transaction each, and a session's `sessions` row (with
the source log's SHA-256) is its checkpoint. A rerun imports only sessions that are
missing or came from other bytes. Two imports of one snapshot, one of them killed
mid-sessions and resumed, give byte-identical `sqlite3 .dump` output: rows and recreated
triggers are written in a fixed order, never in Go map order.

## Verify

Blocking findings:

- The home was imported from another snapshot (`meta.sourceManifest`), or a snapshot
  file differs from the manifest.
- The import did not finish.
- `state.json` differs field by field, or entity order differs.
- A settings document differs.
- A table differs in row count or content digest over the shared columns, or a source
  column has no place in the new schema.
- An attachment or copied file differs.
- A session's stored event count differs.
- A session came from other bytes than the snapshot holds.
- In a random sample of 50 sessions (`--seed` makes the sample repeatable), a header or
  event line differs.
- A credential or secret has no vault item.
- The imported session set differs from the rule recomputed from the snapshot, in
  either direction, or a session's reason or archived flag differs.

Warnings: an imported session whose parent was not imported.

## Reading the store

`internal/store`: `OpenHome(ctx, dir)` opens and migrates both databases, backing up
an older one to `backups/` first. `Home.Read(ctx, func(*ReadTx) error)` runs one read
transaction. `ReadTx` offers `Meta`, `Revision`, `Team`, `Entities(kind)`,
`Entity(kind, id)`, `Settings(name)`, `Records(collection)`, `Query(sql, …)` for the
JS-shaped tables, `Session(id)`, `SessionIDs()` and `Events(id, Page)`.
