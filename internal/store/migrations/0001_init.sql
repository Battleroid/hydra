CREATE TABLE jobs (
    id          TEXT PRIMARY KEY,
    status      TEXT NOT NULL,
    host        TEXT NOT NULL DEFAULT '',
    title       TEXT NOT NULL DEFAULT '',
    page_url    TEXT NOT NULL,
    rule        TEXT NOT NULL DEFAULT '',
    dest_path   TEXT NOT NULL DEFAULT '',
    error       TEXT NOT NULL DEFAULT '',
    attempts    INTEGER NOT NULL DEFAULT 0,
    hidden      INTEGER NOT NULL DEFAULT 0,
    size        INTEGER NOT NULL DEFAULT 0,
    request     TEXT NOT NULL,             -- core.Request JSON
    resolved    TEXT,                      -- core.Resolved JSON
    progress    TEXT,                      -- core.Progress JSON (last persisted)
    created_at  INTEGER NOT NULL,          -- unix ms
    updated_at  INTEGER NOT NULL,
    started_at  INTEGER,
    ended_at    INTEGER
);
CREATE INDEX jobs_status ON jobs(status, created_at);
CREATE INDEX jobs_created ON jobs(created_at);
CREATE INDEX jobs_host ON jobs(host);

CREATE TABLE attempts (
    job_id      TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    n           INTEGER NOT NULL,
    started_at  INTEGER NOT NULL,
    ended_at    INTEGER,
    resolver    TEXT NOT NULL DEFAULT '',
    media_url   TEXT NOT NULL DEFAULT '',
    error       TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (job_id, n)
);

CREATE TABLE logs (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id  TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    at      INTEGER NOT NULL,
    level   TEXT NOT NULL,
    msg     TEXT NOT NULL
);
CREATE INDEX logs_job ON logs(job_id, id);

CREATE TABLE tokens (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL,
    prefix      TEXT NOT NULL,
    hash        TEXT NOT NULL UNIQUE,      -- hex sha256 of the plaintext
    created_at  INTEGER NOT NULL,
    last_used   INTEGER
);
