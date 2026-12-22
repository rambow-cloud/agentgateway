CREATE TABLE IF NOT EXISTS budget_attribute_scopes (
    budget_id TEXT PRIMARY KEY REFERENCES budget_usage(budget_id) ON DELETE CASCADE,
    attribute_scope TEXT NOT NULL
);
