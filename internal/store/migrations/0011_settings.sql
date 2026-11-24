-- Runtime settings changed in the UI (internal/settings). A row overrides the
-- environment's value for its key; deleting it ("reset to default") lets the
-- environment or the built-in default apply again.
CREATE TABLE settings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,     -- JSON
    updated_at INTEGER NOT NULL   -- unix ms
);
