-- The tables Godbot 0.2.71 keeps in godbot.sqlite3 and usage.sqlite, as its JS
-- install code creates them (records: src/host/store.js; board_*: work-board-index.js,
-- work-board-comment-store.js, work-board-lifecycle.js; usage: core/usage.js).
-- Imported rows keep these exact shapes, so read projections can use the JS queries.
CREATE TABLE board_artifact_versions (
    file_id TEXT PRIMARY KEY, number INTEGER NOT NULL, artifact_key TEXT NOT NULL,
    version INTEGER NOT NULL, created INTEGER NOT NULL, UNIQUE(number,artifact_key,version)
  );
CREATE TABLE board_cards (
    number INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, scope TEXT NOT NULL DEFAULT '',
    source_id TEXT NOT NULL, origin_key TEXT UNIQUE, meta TEXT NOT NULL DEFAULT '{}', summary TEXT,
    UNIQUE(kind,scope,source_id));
CREATE TABLE board_comment_files (
    id TEXT PRIMARY KEY, comment_id TEXT NOT NULL, name TEXT NOT NULL, mime TEXT NOT NULL, bytes BLOB NOT NULL
  );
CREATE TABLE board_comment_requests (
    id TEXT PRIMARY KEY, number INTEGER NOT NULL, comment_id TEXT NOT NULL, fingerprint TEXT NOT NULL
  );
CREATE TABLE board_comment_routes (
    number INTEGER NOT NULL, bot_id TEXT NOT NULL, session_id TEXT NOT NULL, PRIMARY KEY(number, bot_id)
  );
CREATE TABLE board_comment_runs (
    id TEXT PRIMARY KEY, number INTEGER NOT NULL, comment_id TEXT NOT NULL, bot_id TEXT NOT NULL,
    state TEXT NOT NULL, session_id TEXT, turn_id INTEGER, reply_id TEXT, created INTEGER NOT NULL,
    mode TEXT, bound_id TEXT, bound_turn INTEGER, retry_of TEXT, reason TEXT
  );
CREATE TABLE board_comments (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    number INTEGER NOT NULL,
    root_id TEXT NOT NULL,
    parent_id TEXT,
    data TEXT NOT NULL
  );
CREATE TABLE board_dirty(kind TEXT NOT NULL, source_id TEXT NOT NULL, PRIMARY KEY(kind,source_id));
CREATE TABLE board_requests(id TEXT PRIMARY KEY,fingerprint TEXT NOT NULL,number INTEGER NOT NULL,outcome TEXT);
CREATE TABLE board_retired_artifacts (id TEXT PRIMARY KEY);
CREATE TABLE board_version(id INTEGER PRIMARY KEY CHECK(id=1),revision INTEGER NOT NULL);
CREATE TABLE board_work_bindings (
      source TEXT PRIMARY KEY, number INTEGER NOT NULL, attempt INTEGER NOT NULL
    );
CREATE TABLE board_work_input_receipts (
      source TEXT PRIMARY KEY, message_id TEXT NOT NULL, session_id TEXT NOT NULL, turn_id INTEGER NOT NULL, fingerprint TEXT NOT NULL
    );
CREATE TABLE board_work_log (
      seq INTEGER PRIMARY KEY AUTOINCREMENT, number INTEGER NOT NULL, data TEXT NOT NULL
    );
CREATE TABLE board_work_outbox (
      id TEXT PRIMARY KEY, number INTEGER NOT NULL, attempt INTEGER NOT NULL, state TEXT NOT NULL, text TEXT NOT NULL
    );
CREATE TABLE board_work_turns (
      session_id TEXT NOT NULL, turn_id INTEGER NOT NULL, number INTEGER NOT NULL, attempt INTEGER NOT NULL,
      bot_id TEXT, kind TEXT NOT NULL DEFAULT 'turn', status TEXT NOT NULL, at INTEGER NOT NULL, updated INTEGER NOT NULL,
      tools INTEGER NOT NULL DEFAULT 0, last_tool TEXT,
      PRIMARY KEY(session_id, turn_id, number)
    );
CREATE TABLE records (
        seq INTEGER PRIMARY KEY AUTOINCREMENT,
        collection TEXT NOT NULL,
        id TEXT NOT NULL,
        data TEXT NOT NULL,
        UNIQUE(collection, id)
      );
CREATE INDEX board_comment_file_owner ON board_comment_files(comment_id);
CREATE INDEX board_comment_roots ON board_comments(number, seq) WHERE parent_id IS NULL;
CREATE INDEX board_comment_run_card ON board_comment_runs(number,created);
CREATE INDEX board_comment_run_owner ON board_comment_runs(comment_id,created);
CREATE INDEX board_comment_send_queue ON board_comment_runs(created) WHERE state='queued';
CREATE INDEX board_comment_thread ON board_comments(number, root_id, seq);
CREATE INDEX board_duplicate ON board_cards(json_extract(meta,'$.duplicateOf'));
CREATE INDEX board_edits ON records(json_extract(data,'$.number'),seq) WHERE collection='boardEditHistory';
CREATE INDEX board_messages ON records(json_extract(data,'$.taskId'),seq) WHERE collection='messages';
CREATE INDEX board_order ON board_cards(json_extract(summary,'$.phase'),
      json_extract(meta,'$.priority') DESC,json_extract(summary,'$.updated') DESC,number DESC);
CREATE INDEX board_order_v2 ON board_cards(json_extract(summary,'$.phase'),
      CASE COALESCE(json_extract(meta,'$.priority'),0) WHEN 0 THEN 2 WHEN 1 THEN 3 WHEN 2 THEN 4 WHEN 3 THEN 1 WHEN 4 THEN 0 ELSE 0 END DESC,json_extract(summary,'$.updated') DESC,number DESC);
CREATE INDEX board_parent ON board_cards(json_extract(meta,'$.parent'));
CREATE INDEX board_waiting_dispatch ON board_cards(number)
        WHERE kind='draft' AND json_extract(meta,'$.dispatchPending') IS NOT NULL;
CREATE INDEX board_work_bindings_card ON board_work_bindings(number);
CREATE INDEX board_work_children ON board_cards(json_extract(meta,'$.work.parent')) WHERE kind='work';
CREATE INDEX board_work_log_card ON board_work_log(number, seq DESC);
CREATE INDEX board_work_outbox_pending ON board_work_outbox(state, number);
CREATE INDEX board_work_turns_card ON board_work_turns(number, at DESC);
CREATE INDEX board_work_turns_open ON board_work_turns(status, number);
CREATE INDEX run_records ON records(collection,json_extract(data,'$.runId'),seq)
        WHERE json_extract(data,'$.runId') IS NOT NULL;
CREATE TRIGGER work_board_DELETE AFTER DELETE ON records
      WHEN OLD.collection IN ('tasks','messages','botTaskDeliveries','automationRuns','fullTeamTasks','fullTeamEvidence') BEGIN INSERT INTO board_dirty SELECT 'task', OLD.id
       WHERE OLD.collection='tasks' AND (OLD.id) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'task', json_extract(OLD.data,'$.taskId')
       WHERE OLD.collection='messages' AND (json_extract(OLD.data,'$.taskId')) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'task', json_extract(OLD.data,'$.taskId')
       WHERE OLD.collection='botTaskDeliveries' AND (json_extract(OLD.data,'$.taskId')) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'run', CASE WHEN json_extract(OLD.data,'$.targetId') IS NOT NULL THEN OLD.id END
       WHERE OLD.collection='automationRuns' AND (CASE WHEN json_extract(OLD.data,'$.targetId') IS NOT NULL THEN OLD.id END) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'run', json_extract(OLD.data,'$.runId')
       WHERE OLD.collection='fullTeamTasks' AND (json_extract(OLD.data,'$.runId')) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'run', json_extract(OLD.data,'$.runId')
       WHERE OLD.collection='fullTeamEvidence' AND (json_extract(OLD.data,'$.runId')) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING; END;
CREATE TRIGGER work_board_INSERT AFTER INSERT ON records
      WHEN NEW.collection IN ('tasks','messages','botTaskDeliveries','automationRuns','fullTeamTasks','fullTeamEvidence') BEGIN INSERT INTO board_dirty SELECT 'task', NEW.id
       WHERE NEW.collection='tasks' AND (NEW.id) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'task', json_extract(NEW.data,'$.taskId')
       WHERE NEW.collection='messages' AND (json_extract(NEW.data,'$.taskId')) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'task', json_extract(NEW.data,'$.taskId')
       WHERE NEW.collection='botTaskDeliveries' AND (json_extract(NEW.data,'$.taskId')) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'run', CASE WHEN json_extract(NEW.data,'$.targetId') IS NOT NULL THEN NEW.id END
       WHERE NEW.collection='automationRuns' AND (CASE WHEN json_extract(NEW.data,'$.targetId') IS NOT NULL THEN NEW.id END) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'run', json_extract(NEW.data,'$.runId')
       WHERE NEW.collection='fullTeamTasks' AND (json_extract(NEW.data,'$.runId')) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'run', json_extract(NEW.data,'$.runId')
       WHERE NEW.collection='fullTeamEvidence' AND (json_extract(NEW.data,'$.runId')) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING; END;
CREATE TRIGGER work_board_UPDATE AFTER UPDATE ON records
      WHEN NEW.collection IN ('tasks','messages','botTaskDeliveries','automationRuns','fullTeamTasks','fullTeamEvidence') BEGIN INSERT INTO board_dirty SELECT 'task', NEW.id
       WHERE NEW.collection='tasks' AND (NEW.id) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'task', json_extract(NEW.data,'$.taskId')
       WHERE NEW.collection='messages' AND (json_extract(NEW.data,'$.taskId')) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'task', json_extract(NEW.data,'$.taskId')
       WHERE NEW.collection='botTaskDeliveries' AND (json_extract(NEW.data,'$.taskId')) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'run', CASE WHEN json_extract(NEW.data,'$.targetId') IS NOT NULL THEN NEW.id END
       WHERE NEW.collection='automationRuns' AND (CASE WHEN json_extract(NEW.data,'$.targetId') IS NOT NULL THEN NEW.id END) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'run', json_extract(NEW.data,'$.runId')
       WHERE NEW.collection='fullTeamTasks' AND (json_extract(NEW.data,'$.runId')) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING;
INSERT INTO board_dirty SELECT 'run', json_extract(NEW.data,'$.runId')
       WHERE NEW.collection='fullTeamEvidence' AND (json_extract(NEW.data,'$.runId')) IS NOT NULL
       ON CONFLICT(kind,source_id) DO NOTHING; END;
CREATE TABLE calls (key TEXT PRIMARY KEY, session TEXT NOT NULL, time INTEGER NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL, kind TEXT NOT NULL, live INTEGER NOT NULL, input INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL, output INTEGER NOT NULL);
CREATE TABLE kinds (session TEXT PRIMARY KEY, kind TEXT NOT NULL);
CREATE TABLE marks (session TEXT PRIMARY KEY, through INTEGER NOT NULL, fold TEXT NOT NULL, sealed INTEGER NOT NULL, listed INTEGER);
CREATE TABLE owners (session TEXT PRIMARY KEY, owner TEXT NOT NULL, name TEXT NOT NULL);
CREATE INDEX calls_session ON calls (session);
