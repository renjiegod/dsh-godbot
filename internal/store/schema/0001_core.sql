-- Godbot's own tables in godbot.db.

-- Store-wide values: revision, source version, import identity, data roots.
CREATE TABLE meta (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
) STRICT;

-- The team's state.json, field by field. Fields holding one object per ID (bots,
-- rooms, agents, ...) live in entities instead; every other field, including ones
-- this version does not know, is kept here verbatim.
CREATE TABLE team_fields (
  name TEXT PRIMARY KEY,
  value TEXT NOT NULL CHECK (json_valid(value))
) STRICT;

-- One row per entity of a keyed state.json field. position keeps the source order;
-- data is the entity verbatim, with any field this version does not read.
CREATE TABLE entities (
  kind TEXT NOT NULL,
  id TEXT NOT NULL,
  position INTEGER NOT NULL,
  data TEXT NOT NULL CHECK (json_valid(data)),
  PRIMARY KEY (kind, id)
) STRICT, WITHOUT ROWID;

-- Settings documents: provider-accounts, provider-usage, sandbox-settings,
-- update-settings, phone, computer-controller, inflight, secrets, ocr, ...
CREATE TABLE settings (
  name TEXT PRIMARY KEY,
  data TEXT NOT NULL CHECK (json_valid(data))
) STRICT;

-- dsh session logs. header is the header line verbatim.
CREATE TABLE sessions (
  id TEXT PRIMARY KEY,
  parent_id TEXT,
  header TEXT NOT NULL CHECK (json_valid(header)),
  created_at INTEGER NOT NULL,
  cwd TEXT NOT NULL,
  event_count INTEGER NOT NULL,
  last_seq INTEGER,
  source_path TEXT NOT NULL,
  source_sha256 TEXT NOT NULL,
  torn_frame INTEGER NOT NULL DEFAULT 0,
  torn_tail_bytes INTEGER NOT NULL DEFAULT 0,
  suppressed_lines INTEGER NOT NULL DEFAULT 0,
  -- Why the session belongs to the team: ref (sessionRefs), archivedCLI (archived in
  -- dsh, still bound to a native CLI session), descendant (subagent or fork).
  reason TEXT NOT NULL,
  -- Listed in dsh's storages/workspace.json global.archivedSessionIds.
  archived INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX sessions_parent ON sessions(parent_id) WHERE parent_id IS NOT NULL;

-- Each committed event line verbatim, in seq order per session.
CREATE TABLE session_events (
  session_id TEXT NOT NULL,
  seq INTEGER NOT NULL,
  type TEXT NOT NULL,
  time INTEGER NOT NULL,
  line TEXT NOT NULL CHECK (json_valid(line)),
  PRIMARY KEY (session_id, seq)
) STRICT, WITHOUT ROWID;
CREATE INDEX session_events_type ON session_events(type, session_id);

-- Attachment blobs under files/, addressed by SHA-256 like dsh's attachments/v1.
CREATE TABLE files (
  path TEXT PRIMARY KEY,
  sha256 TEXT NOT NULL,
  bytes INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

-- dsh storages Godbot depends on: workspace.json, schedule.json.
CREATE TABLE dsh_storages (
  name TEXT PRIMARY KEY,
  data TEXT NOT NULL CHECK (json_valid(data))
) STRICT;

-- The profile's model and policy configuration (cordis.patch.yml sections).
CREATE TABLE model_config (
  id TEXT PRIMARY KEY,
  data TEXT NOT NULL CHECK (json_valid(data))
) STRICT;

-- Credential references a provider names. The value is in the vault, never here.
CREATE TABLE credential_refs (
  ref TEXT PRIMARY KEY,
  vault_item TEXT NOT NULL,
  kind TEXT NOT NULL
) STRICT;

-- Directory trees copied as they are (memory, ledger, learning, ...): one row per file.
CREATE TABLE copied_files (
  tree TEXT NOT NULL,
  path TEXT NOT NULL,
  sha256 TEXT NOT NULL,
  bytes INTEGER NOT NULL,
  PRIMARY KEY (tree, path)
) STRICT, WITHOUT ROWID;

-- Import checkpoints: a step that finished is skipped when the import runs again.
CREATE TABLE import_steps (
  step TEXT PRIMARY KEY,
  state TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(detail))
) STRICT;
