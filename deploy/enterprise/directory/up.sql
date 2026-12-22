-- Run in the existing configuration store schema. The source and projection
-- change in the same transaction, including SCIM, deprovisioning and rollback.
BEGIN;
\ir scope.sql
LOCK TABLE agw_config_resources IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE IF NOT EXISTS agw_directory_history (
    uid uuid NOT NULL,
    revision bigint NOT NULL,
    updated_at timestamptz NOT NULL,
    deleted_at timestamptz,
    document jsonb NOT NULL,
    PRIMARY KEY (uid, revision)
);

-- One active issuer and directory per configuration store. Local IDs are
-- scoped to that directory. The issuer and source version always travel together.
CREATE TABLE IF NOT EXISTS agw_directory_current (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    uid uuid NOT NULL,
    revision bigint NOT NULL,
    issuer text NOT NULL CHECK (btrim(issuer) <> ''),
    FOREIGN KEY (uid, revision) REFERENCES agw_directory_history
);
CREATE TABLE IF NOT EXISTS agw_directory_users (
    id text PRIMARY KEY CHECK (btrim(id) <> ''),
    name text NOT NULL CHECK (btrim(name) <> ''),
    suspended boolean NOT NULL
);
CREATE TABLE IF NOT EXISTS agw_directory_organizations (
    id text PRIMARY KEY CHECK (btrim(id) <> ''),
    name text NOT NULL UNIQUE CHECK (btrim(name) <> ''),
    allowed_models jsonb NOT NULL
);
CREATE TABLE IF NOT EXISTS agw_directory_workspaces (
    organization text REFERENCES agw_directory_organizations,
    id text CHECK (btrim(id) <> ''),
    name text NOT NULL CHECK (btrim(name) <> ''),
    allowed_models jsonb NOT NULL,
    PRIMARY KEY (organization, id),
    UNIQUE (organization, name)
);
CREATE TABLE IF NOT EXISTS agw_directory_members (
    organization text REFERENCES agw_directory_organizations,
    subject text REFERENCES agw_directory_users,
    member boolean NOT NULL,
    admin boolean NOT NULL,
    PRIMARY KEY (organization, subject),
    CHECK (member OR admin)
);
CREATE INDEX IF NOT EXISTS agw_directory_by_subject ON agw_directory_members (subject, organization);
CREATE TABLE IF NOT EXISTS agw_directory_bindings (
    organization text,
    workspace text,
    subject text,
    role text NOT NULL CHECK (role IN ('workspaceAdmin', 'viewer', 'developer')),
    allowed_models jsonb NOT NULL,
    expires_at bigint,
    PRIMARY KEY (organization, workspace, subject),
    FOREIGN KEY (organization, workspace) REFERENCES agw_directory_workspaces,
    FOREIGN KEY (organization, subject) REFERENCES agw_directory_members
);

-- Keep explicit grants separate. The original resolver still owns group
-- inheritance, exclusions and expiration. Never turn those into direct access.
CREATE OR REPLACE FUNCTION agw_directory_project() RETURNS void
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
DECLARE
    src agw_config_resources%ROWTYPE;
    doc jsonb;
BEGIN
    SELECT * INTO src FROM agw_config_resources WHERE kind='rbac.directory' AND id='default';
    IF FOUND THEN
        doc := src.value_json;
        INSERT INTO agw_directory_history VALUES (src.uid, src.revision, src.updated_at, src.deleted_at, doc)
        ON CONFLICT DO NOTHING;
        IF NOT EXISTS (SELECT FROM agw_directory_history WHERE uid=src.uid AND revision=src.revision
                       AND document=doc AND deleted_at IS NOT DISTINCT FROM src.deleted_at) THEN
            RAISE EXCEPTION 'Directory changed without a new revision';
        END IF;
        IF EXISTS (SELECT FROM agw_directory_current WHERE uid=src.uid AND revision=src.revision) THEN
            RETURN;
        END IF;
    END IF;

    DELETE FROM agw_directory_bindings;
    DELETE FROM agw_directory_members;
    DELETE FROM agw_directory_workspaces;
    DELETE FROM agw_directory_organizations;
    DELETE FROM agw_directory_users;
    DELETE FROM agw_directory_current;
    IF src.uid IS NULL OR src.deleted_at IS NOT NULL THEN RETURN; END IF;
    IF jsonb_typeof(doc->'issuer') IS DISTINCT FROM 'string' OR EXISTS (
        SELECT FROM unnest(ARRAY['users','organizations','workspaces','bindings']) k
        WHERE jsonb_typeof(doc->k) IS DISTINCT FROM 'array'
    ) THEN
        RAISE EXCEPTION 'Incomplete rbac.directory/default';
    END IF;

    INSERT INTO agw_directory_current (uid, revision, issuer) VALUES (src.uid, src.revision, doc->>'issuer');
    INSERT INTO agw_directory_users
        SELECT u->>'id', u->>'name', coalesce(doc->'suspended' ? (u->>'id'), false)
        FROM jsonb_array_elements(doc->'users') u;
    INSERT INTO agw_directory_organizations
        SELECT o->>'id', o->>'name', o->'allowedModels' FROM jsonb_array_elements(doc->'organizations') o;
    INSERT INTO agw_directory_workspaces
        SELECT w->>'organization', w->>'id', w->>'name', w->'allowedModels'
        FROM jsonb_array_elements(doc->'workspaces') w;
    INSERT INTO agw_directory_members
        SELECT o->>'id', person, bool_or(field='members'), bool_or(field='admins')
        FROM jsonb_array_elements(doc->'organizations') o
        CROSS JOIN (VALUES ('members'), ('admins')) f(field)
        CROSS JOIN LATERAL jsonb_array_elements_text(o->field) m(person)
        GROUP BY o->>'id', person;
    INSERT INTO agw_directory_bindings
        SELECT b#>>'{scope,organization}', b#>>'{scope,workspace}', b#>>'{scope,user}',
               b->>'role', b->'allowedModels', (b->>'expiresAt')::bigint
        FROM jsonb_array_elements(doc->'bindings') b;
    IF EXISTS (
        SELECT FROM jsonb_array_elements_text(doc->'suspended') s(subject)
        WHERE NOT EXISTS (SELECT FROM agw_directory_users WHERE id=s.subject)
    ) OR EXISTS (
        SELECT FROM jsonb_array_elements(doc->'groups') g
        WHERE NOT EXISTS (SELECT FROM agw_directory_organizations WHERE id=g->>'organization')
           OR EXISTS (SELECT FROM jsonb_array_elements_text(g->'members') m(person)
                      WHERE NOT EXISTS (SELECT FROM agw_directory_members
                                        WHERE organization=g->>'organization' AND subject=m.person))
           OR EXISTS (SELECT FROM jsonb_array_elements(g->'grants') grant_doc
                      WHERE NOT EXISTS (SELECT FROM agw_directory_workspaces
                                        WHERE organization=g->>'organization' AND id=grant_doc->>'workspace'))
    ) THEN
        RAISE EXCEPTION 'Orphaned suspension, group member or group grant in rbac.directory/default';
    END IF;
END $$;

CREATE OR REPLACE FUNCTION agw_directory_sync() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    PERFORM agw_directory_project();
    RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER agw_directory_write AFTER INSERT OR UPDATE ON agw_config_resources
    FOR EACH ROW WHEN (NEW.kind='rbac.directory' AND NEW.id='default')
    EXECUTE FUNCTION agw_directory_sync();
CREATE OR REPLACE TRIGGER agw_directory_remove AFTER DELETE OR UPDATE OF kind, id ON agw_config_resources
    FOR EACH ROW WHEN (OLD.kind='rbac.directory' AND OLD.id='default')
    EXECUTE FUNCTION agw_directory_sync();
CREATE OR REPLACE TRIGGER agw_directory_clear AFTER TRUNCATE ON agw_config_resources
    FOR EACH STATEMENT EXECUTE FUNCTION agw_directory_sync();
REVOKE EXECUTE ON FUNCTION agw_directory_project(), agw_directory_sync() FROM PUBLIC;
SELECT agw_directory_project();
\ir page.sql
\ir profiles.sql
COMMIT;
