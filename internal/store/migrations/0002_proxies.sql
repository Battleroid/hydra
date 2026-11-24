-- Download proxy pool (internal/proxypool). Stats are written behind, in
-- batches; the pool keeps the live copy in memory.
CREATE TABLE proxies (
    id             TEXT PRIMARY KEY,          -- hash of host:port and username
    scheme         TEXT NOT NULL DEFAULT '',  -- http | https | socks5 | socks5h; '' until detected
    host           TEXT NOT NULL,
    port           INTEGER NOT NULL,
    username       TEXT NOT NULL DEFAULT '',
    password       TEXT NOT NULL DEFAULT '',
    source         TEXT NOT NULL,             -- manual | file | a list URL
    disabled       INTEGER NOT NULL DEFAULT 0,
    state          TEXT NOT NULL DEFAULT '',  -- healthy | cooling | dead | '' (unchecked)
    latency_ms     INTEGER NOT NULL DEFAULT 0,
    succ           REAL NOT NULL DEFAULT 0,   -- decayed success count
    fail           REAL NOT NULL DEFAULT 0,   -- decayed failure count
    total_ok       INTEGER NOT NULL DEFAULT 0,
    total_fail     INTEGER NOT NULL DEFAULT 0,
    consec         INTEGER NOT NULL DEFAULT 0, -- failures in a row
    bps            REAL NOT NULL DEFAULT 0,   -- download throughput, smoothed
    last_error     TEXT NOT NULL DEFAULT '',
    decay_at       INTEGER,                   -- unix ms the decayed counts are as of
    last_checked   INTEGER,
    last_ok        INTEGER,
    cooldown_until INTEGER,
    dead_since     INTEGER,
    added_at       INTEGER NOT NULL
);
CREATE INDEX proxies_source ON proxies(source);

CREATE TABLE proxy_sources (
    url         TEXT PRIMARY KEY,             -- free-list URL added in the UI
    scheme      TEXT NOT NULL DEFAULT '',     -- scheme for bare ip:port lines
    added_at    INTEGER NOT NULL,
    last_fetch  INTEGER,
    last_error  TEXT NOT NULL DEFAULT ''
);
