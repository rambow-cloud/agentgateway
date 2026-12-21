-- One fleet per logical configuration store (database or isolated PG schema).
-- Shared directory, keys, counters and request logs follow this same boundary.
CREATE TABLE agw_fleet (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    name TEXT NOT NULL,
    issuer TEXT NOT NULL,
    active_id TEXT
);
CREATE TABLE agw_fleet_instances (
    id TEXT PRIMARY KEY,
    gateway TEXT NOT NULL,
    started_ms BIGINT NOT NULL,
    heartbeat_ms BIGINT NOT NULL,
    baseline TEXT NOT NULL,
    version TEXT NOT NULL,
    applied BIGINT,
    rejection TEXT
);
CREATE INDEX agw_fleet_live ON agw_fleet_instances (heartbeat_ms, gateway);
-- Snapshot content is immutable. A new proposal always requires a new approval.
CREATE TABLE agw_releases (
    id TEXT PRIMARY KEY,
    created_ms BIGINT NOT NULL,
    base_generation BIGINT NOT NULL,
    baseline TEXT NOT NULL,
    parent_id TEXT,
    config_json TEXT NOT NULL,
    author TEXT NOT NULL,
    approver TEXT,
    executor TEXT,
    deployed_generation BIGINT UNIQUE,
    rollback_of TEXT,
    discarded BOOLEAN NOT NULL DEFAULT FALSE,
    reason TEXT NOT NULL
);
CREATE INDEX agw_releases_recent ON agw_releases (created_ms);

-- Existing Standalone writers already lock the generation row before
-- changing resources. Fleet adoption locks the same row, so even a writer
-- started before adoption cannot commit unreviewed production changes.
CREATE FUNCTION agw_guard_fleet_write() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM agw_fleet WHERE id=1) THEN
        IF TG_OP <> 'DELETE' AND NEW.kind = 'session.key' AND TG_OP = 'INSERT' THEN
            RETURN NEW;
        END IF;
        IF TG_OP <> 'DELETE' AND NEW.kind IN ('rbac.directory','llm.apiKey')
           AND current_setting('agentgateway.directory_write', true) = 'on' THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'Production configuration requires a fleet release';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER agw_check_fleet_write
    BEFORE INSERT OR UPDATE OR DELETE ON agw_config_resources
    FOR EACH ROW EXECUTE FUNCTION agw_guard_fleet_write();
