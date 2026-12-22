-- Spool replay must retain the original snapshot even after lookup is disabled.
CREATE TABLE agw_usage_attributions (
    event_id text PRIMARY KEY REFERENCES agw_usage_events(id),
    snapshot jsonb NOT NULL
);
