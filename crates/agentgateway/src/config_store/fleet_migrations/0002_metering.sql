CREATE TABLE agw_usage_events (
    id TEXT PRIMARY KEY,
    version INTEGER NOT NULL,
    gateway TEXT NOT NULL,
    organization TEXT NOT NULL,
    workspace TEXT NOT NULL,
    principal TEXT NOT NULL,
    cost_center TEXT NOT NULL,
    price_version TEXT NOT NULL,
    allocation_bps BIGINT NOT NULL,
    started_ms BIGINT NOT NULL,
    completed_ms BIGINT NOT NULL,
    delivered_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE agw_charges (
    event_id TEXT NOT NULL REFERENCES agw_usage_events(id),
    attempt INTEGER NOT NULL,
    kind TEXT NOT NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    catalog TEXT NOT NULL,
    status INTEGER,
    streaming BOOLEAN NOT NULL,
    interrupted BOOLEAN NOT NULL,
    input_tokens BIGINT,
    cached_tokens BIGINT,
    output_tokens BIGINT,
    tokens BIGINT,
    supplier_nanos BIGINT,
    allocation_nanos BIGINT,
    currency TEXT NOT NULL DEFAULT 'USD',
    service_month TEXT NOT NULL,
    book_month TEXT NOT NULL,
    PRIMARY KEY(event_id,attempt)
);
CREATE INDEX agw_usage_tenant ON agw_usage_events(organization,workspace,started_ms);
CREATE INDEX agw_charges_period ON agw_charges(book_month,event_id);

CREATE TABLE agw_statements (
    organization TEXT NOT NULL,
    period TEXT NOT NULL,
    closed_by TEXT NOT NULL,
    closed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    snapshot TEXT NOT NULL,
    PRIMARY KEY(organization, period)
);
CREATE TABLE agw_adjustments (
    id TEXT PRIMARY KEY,
    organization TEXT NOT NULL,
    workspace TEXT NOT NULL,
    period TEXT NOT NULL,
    cost_center TEXT NOT NULL,
    category TEXT NOT NULL,
    amount_nanos BIGINT NOT NULL,
    reason TEXT NOT NULL,
    actor TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE agw_team_months (
    id BIGSERIAL PRIMARY KEY,
    organization TEXT NOT NULL,
    workspace TEXT NOT NULL,
    name TEXT NOT NULL,
    period TEXT NOT NULL,
    zone TEXT NOT NULL,
    unit TEXT NOT NULL,
    ceiling BIGINT NOT NULL CHECK(ceiling > 0),
    mode TEXT NOT NULL,
    used BIGINT NOT NULL DEFAULT 0,
    reserved BIGINT NOT NULL DEFAULT 0 CHECK(reserved >= 0),
    overflow BIGINT NOT NULL DEFAULT 0,
    unknown BIGINT NOT NULL DEFAULT 0,
    UNIQUE(organization,workspace,name,period)
);
CREATE TABLE agw_team_holds (
    event_id TEXT NOT NULL,
    bucket BIGINT NOT NULL REFERENCES agw_team_months(id),
    amount BIGINT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    thresholds SMALLINT[] NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending',
    PRIMARY KEY(event_id,bucket)
);
CREATE INDEX agw_expiring ON agw_team_holds(bucket,expires_at) WHERE state='pending';
CREATE TABLE agw_team_alerts (
    bucket BIGINT NOT NULL REFERENCES agw_team_months(id),
    threshold SMALLINT NOT NULL,
    observed BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY(bucket,threshold)
);
