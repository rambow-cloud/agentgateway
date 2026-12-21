-- Empty principal preserves existing organization and workspace buckets and holds.
ALTER TABLE agw_team_months
    ADD COLUMN principal TEXT NOT NULL DEFAULT '',
    DROP CONSTRAINT agw_team_months_organization_workspace_name_period_key,
    ADD UNIQUE (organization, workspace, principal, name, period);
