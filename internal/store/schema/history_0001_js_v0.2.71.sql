-- execution.sqlite of Godbot 0.2.71 (src/host/team-runtime/execution-history.js).
CREATE TABLE execution_events (
        seq INTEGER PRIMARY KEY, part TEXT NOT NULL, turn INTEGER NOT NULL, identity TEXT NOT NULL, data TEXT NOT NULL,
        UNIQUE(part, turn, identity)
      ) STRICT;
CREATE TABLE execution_restarts (
        part TEXT NOT NULL, turn INTEGER NOT NULL, checkpoint TEXT NOT NULL,
        resumed_turn INTEGER, needs_retry INTEGER NOT NULL DEFAULT 0,
        PRIMARY KEY(part, turn)
      ) STRICT;
CREATE TABLE execution_turns (
        part TEXT NOT NULL, turn INTEGER NOT NULL, started_at TEXT NOT NULL, ended_at TEXT,
        PRIMARY KEY(part, turn)
      ) STRICT;
CREATE INDEX execution_by_turn ON execution_events(part, turn, seq);
