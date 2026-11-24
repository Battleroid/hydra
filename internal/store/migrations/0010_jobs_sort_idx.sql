-- Indexes for the queue's sortable columns and the rule: and kind: filters.
-- The kind lives inside the resolved JSON; an expression index on it avoids a
-- column, a backfill and a change to the write path. Queries must spell the
-- expression exactly as it is here (see kindExpr in store.go) to use it.
CREATE INDEX jobs_updated ON jobs(updated_at);
CREATE INDEX jobs_size    ON jobs(size);
CREATE INDEX jobs_rule    ON jobs(rule);
CREATE INDEX jobs_dest    ON jobs(dest_path COLLATE NOCASE);
CREATE INDEX jobs_title   ON jobs(title COLLATE NOCASE);
CREATE INDEX jobs_kind    ON jobs(COALESCE(json_extract(resolved, '$.kind'), ''));
