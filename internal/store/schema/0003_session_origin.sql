-- Sessions Godbot creates itself (P2) live next to the ones the import copied from
-- dsh. origin tells them apart: an 'import' row keeps describing the log it came
-- from (source_path, source_sha256, and source_events/source_last_seq, the part of
-- session_events the import wrote); a 'go' row has no source at all, and its reason
-- is 'created'. event_count and last_seq follow the live log: the session store
-- advances them with every append, also when it continues an imported session.
-- contracts/semantics/session-log.md §1.
CREATE TABLE sessions_next (
  id TEXT PRIMARY KEY,
  parent_id TEXT,
  header TEXT NOT NULL CHECK (json_valid(header)),
  created_at INTEGER NOT NULL,
  cwd TEXT NOT NULL,
  event_count INTEGER NOT NULL,
  last_seq INTEGER,
  origin TEXT NOT NULL DEFAULT 'import' CHECK (origin IN ('import', 'go')),
  source_path TEXT,
  source_sha256 TEXT,
  source_events INTEGER,
  source_last_seq INTEGER,
  torn_frame INTEGER NOT NULL DEFAULT 0,
  torn_tail_bytes INTEGER NOT NULL DEFAULT 0,
  suppressed_lines INTEGER NOT NULL DEFAULT 0,
  -- Why the session belongs to the team: ref (sessionRefs), archivedCLI (archived in
  -- dsh, still bound to a native CLI session), exchangeTurns, descendant (subagent or
  -- fork) for imported sessions; created for a session this host created.
  reason TEXT NOT NULL,
  -- Listed in dsh's storages/workspace.json global.archivedSessionIds.
  archived INTEGER NOT NULL DEFAULT 0,
  CHECK (CASE origin
    WHEN 'import' THEN source_path IS NOT NULL AND source_sha256 IS NOT NULL AND source_events IS NOT NULL
      AND (source_events = 0) = (source_last_seq IS NULL) AND reason <> 'created'
    ELSE source_path IS NULL AND source_sha256 IS NULL AND source_events IS NULL AND source_last_seq IS NULL
      AND torn_frame = 0 AND torn_tail_bytes = 0 AND suppressed_lines = 0 AND reason = 'created'
  END)
) STRICT;

INSERT INTO sessions_next(id, parent_id, header, created_at, cwd, event_count, last_seq, origin, source_path,
  source_sha256, source_events, source_last_seq, torn_frame, torn_tail_bytes, suppressed_lines, reason, archived)
SELECT id, parent_id, header, created_at, cwd, event_count, last_seq, 'import', source_path,
  source_sha256, event_count, last_seq, torn_frame, torn_tail_bytes, suppressed_lines, reason, archived
FROM sessions;

DROP TABLE sessions;
ALTER TABLE sessions_next RENAME TO sessions;
CREATE INDEX sessions_parent ON sessions(parent_id) WHERE parent_id IS NOT NULL;
