-- Keep just the latest commit marker for each xDS proxy process.
CREATE TABLE IF NOT EXISTS budget_flush_receipts (
    writer UUID PRIMARY KEY,
    batch UUID NOT NULL,
    expires_at BIGINT NOT NULL
);
