-- Separate migration history so a Standalone rollback leaves audit evidence intact.
CREATE TABLE agw_audit (
    id TEXT PRIMARY KEY,
    issuer TEXT NOT NULL,
    request_id TEXT NOT NULL,
    resource_id TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL DEFAULT '',
    persistence TEXT NOT NULL DEFAULT '',
    occurred_ms BIGINT NOT NULL,
    actor TEXT NOT NULL,
    origin TEXT NOT NULL,
    action TEXT NOT NULL,
    resource TEXT NOT NULL,
    target TEXT NOT NULL DEFAULT '',
    organization TEXT NOT NULL DEFAULT '',
    workspace TEXT NOT NULL DEFAULT '',
    generation BIGINT,
    status BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX agw_audit_time ON agw_audit(issuer, occurred_ms DESC, id DESC);
CREATE INDEX agw_audit_actor ON agw_audit(issuer, actor, occurred_ms DESC);
CREATE INDEX agw_audit_scope ON agw_audit(issuer, organization, workspace, occurred_ms DESC);
CREATE INDEX agw_audit_resource ON agw_audit(issuer, resource, occurred_ms DESC);
