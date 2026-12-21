-- Each destination receives only its own organization's finalized audit rows.
-- Keep the chain of commitments after local evidence expires.
CREATE TABLE agw_archive_scopes (
    issuer text NOT NULL,
    organization text NOT NULL,
    destination text NOT NULL,
    retention_days integer NOT NULL CHECK (retention_days BETWEEN 1 AND 36500),
    revision bigint NOT NULL DEFAULT 0,
    held boolean NOT NULL DEFAULT false,
    PRIMARY KEY (issuer, organization)
);
CREATE TABLE agw_archive_batches (
    issuer text NOT NULL,
    organization text NOT NULL,
    sequence bigint NOT NULL,
    digest text NOT NULL,
    previous text NOT NULL,
    count integer NOT NULL,
    last_ms bigint NOT NULL,
    archived boolean NOT NULL DEFAULT false,
    delivered boolean NOT NULL DEFAULT false,
    failures integer NOT NULL DEFAULT 0,
    retry_at timestamptz NOT NULL DEFAULT now(),
    purged_at timestamptz,
    PRIMARY KEY (issuer, organization, sequence),
    FOREIGN KEY (issuer, organization) REFERENCES agw_archive_scopes
);
CREATE TABLE agw_archive_entries (
    issuer text NOT NULL,
    organization text NOT NULL,
    sequence bigint NOT NULL,
    event text PRIMARY KEY REFERENCES agw_audit ON DELETE CASCADE,
    FOREIGN KEY (issuer, organization, sequence) REFERENCES agw_archive_batches
);
CREATE INDEX agw_archive_batch_rows ON agw_archive_entries(issuer, organization, sequence);
