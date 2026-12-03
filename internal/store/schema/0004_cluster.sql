CREATE TABLE cluster_workers (
    id TEXT PRIMARY KEY, name TEXT NOT NULL, capabilities TEXT NOT NULL CHECK(json_valid(capabilities)),
    lastSeenAt INTEGER NOT NULL DEFAULT 0, advertisedCapabilities TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(advertisedCapabilities)),
    enabled INTEGER NOT NULL CHECK(enabled IN (0,1))
) STRICT;
CREATE TABLE cluster_jobs (
    id TEXT PRIMARY KEY, number INTEGER NOT NULL REFERENCES board_cards(number),
    snapshot TEXT NOT NULL CHECK(json_valid(snapshot)), workerId TEXT REFERENCES cluster_workers(id), capability TEXT NOT NULL,
    attempt INTEGER NOT NULL, requirementsRevision INTEGER NOT NULL,
    requestId TEXT UNIQUE NOT NULL, fingerprint TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('queued','claimed','running','completed','failed','cancelled','superseded')),
    sequence INTEGER NOT NULL DEFAULT 0, summary TEXT NOT NULL DEFAULT '',
    createdAt INTEGER NOT NULL, updatedAt INTEGER NOT NULL,
    UNIQUE(number,attempt)
) STRICT;
CREATE INDEX cluster_jobs_worker ON cluster_jobs(workerId, state, createdAt);
CREATE UNIQUE INDEX cluster_one_active_attempt ON cluster_jobs(number) WHERE state IN ('queued','claimed','running');
CREATE UNIQUE INDEX cluster_one_running_per_worker ON cluster_jobs(workerId) WHERE state IN ('claimed','running');
CREATE TABLE cluster_reports (
    jobId TEXT NOT NULL REFERENCES cluster_jobs(id), sequence INTEGER NOT NULL, fingerprint TEXT NOT NULL,
    PRIMARY KEY (jobId,sequence)
) STRICT, WITHOUT ROWID;
CREATE TABLE cluster_artifacts (
    jobId TEXT NOT NULL REFERENCES cluster_jobs(id), name TEXT NOT NULL, size INTEGER NOT NULL,
    sha256 TEXT NOT NULL, data TEXT NOT NULL, PRIMARY KEY(jobId,name)
) STRICT, WITHOUT ROWID;

CREATE TABLE cluster_bot_runs (
    origin TEXT PRIMARY KEY, fingerprint TEXT NOT NULL, number INTEGER NOT NULL REFERENCES board_cards(number),
    state TEXT NOT NULL CHECK(state IN ('running','completed','failed')), result TEXT NOT NULL DEFAULT ''
) STRICT;
