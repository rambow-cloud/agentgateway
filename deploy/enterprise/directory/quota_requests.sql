-- PostgreSQL schema for M18 personal quota requests, delegated approvals, and temporary extensions.

CREATE TABLE IF NOT EXISTS agw_quota_approvers (
    id TEXT PRIMARY KEY,
    approver TEXT NOT NULL,
    organization TEXT NOT NULL,
    workspace TEXT NOT NULL DEFAULT '',
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_quota_approvers_lookup
    ON agw_quota_approvers (approver, organization, workspace, expires_at);

CREATE TABLE IF NOT EXISTS agw_quota_requests (
    id TEXT PRIMARY KEY,
    idempotency_key TEXT NOT NULL,
    organization TEXT NOT NULL,
    workspace TEXT NOT NULL DEFAULT '',
    applicant TEXT NOT NULL,
    target_uid TEXT NOT NULL DEFAULT '',
    budget_name TEXT NOT NULL,
    entry_name TEXT NOT NULL,
    subject TEXT NOT NULL DEFAULT '',
    unit TEXT NOT NULL CHECK (unit IN ('USD', 'Tokens')),
    window_label TEXT NOT NULL DEFAULT '',
    base_limit NUMERIC(28, 9) NOT NULL CHECK (base_limit >= 0),
    delta_amount NUMERIC(28, 9) NOT NULL CHECK (delta_amount > 0),
    resource_version TEXT NOT NULL DEFAULT '',
    duration_hours INTEGER NOT NULL CHECK (duration_hours >= 1 AND duration_hours <= 720),
    reason TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('pending', 'withdrawn', 'approved', 'rejected', 'expired')),
    approver TEXT,
    decision_reason TEXT,
    decided_at TIMESTAMPTZ,
    version BIGINT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (applicant, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idx_quota_requests_scope
    ON agw_quota_requests (organization, workspace, status, created_at DESC);

CREATE TABLE IF NOT EXISTS agw_quota_extensions (
    id TEXT PRIMARY KEY,
    approval_id TEXT NOT NULL UNIQUE,
    request_id TEXT NOT NULL REFERENCES agw_quota_requests(id),
    organization TEXT NOT NULL,
    workspace TEXT NOT NULL DEFAULT '',
    target_uid TEXT NOT NULL DEFAULT '',
    budget_name TEXT NOT NULL,
    entry_name TEXT NOT NULL,
    subject TEXT NOT NULL DEFAULT '',
    unit TEXT NOT NULL CHECK (unit IN ('USD', 'Tokens')),
    base_limit NUMERIC(28, 9) NOT NULL CHECK (base_limit >= 0),
    delta_amount NUMERIC(28, 9) NOT NULL CHECK (delta_amount > 0),
    effective_from TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ,
    revoked_by TEXT,
    revoke_reason TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (effective_from < expires_at)
);

CREATE INDEX IF NOT EXISTS idx_quota_extensions_active
    ON agw_quota_extensions (budget_name, entry_name, subject, expires_at)
    WHERE revoked_at IS NULL;
