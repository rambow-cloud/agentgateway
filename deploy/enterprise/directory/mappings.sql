-- Optional, after up.sql. Inventory is observed by a trusted cluster adapter,
-- never accepted from a browser. A new watch lifetime gets a new registration.
BEGIN;
\ir scope.sql

CREATE TABLE IF NOT EXISTS agw_directory_resources (
    cluster text NOT NULL CHECK (octet_length(cluster) BETWEEN 1 AND 128),
    uid text NOT NULL CHECK (octet_length(uid) BETWEEN 1 AND 128),
    api_version text NOT NULL CHECK (octet_length(api_version) BETWEEN 1 AND 320),
    kind text NOT NULL CHECK (octet_length(kind) BETWEEN 1 AND 128),
    namespace text NOT NULL CHECK (octet_length(namespace) <= 63),
    name text NOT NULL CHECK (octet_length(name) BETWEEN 1 AND 253),
    dimensions text[] NOT NULL,
    registration uuid NOT NULL DEFAULT gen_random_uuid(),
    observed_until timestamptz NOT NULL,
    PRIMARY KEY (cluster, uid),
    UNIQUE (cluster, api_version, kind, namespace, name)
);

-- Append-only, including releases (dimension IS NULL). Keep the original
-- identity even when inventory and directory projections are rebuilt.
CREATE TABLE IF NOT EXISTS agw_directory_mappings (
    cluster text NOT NULL,
    uid text NOT NULL,
    version bigint NOT NULL,
    directory_uid uuid NOT NULL,
    directory_revision bigint NOT NULL,
    organization text NOT NULL,
    workspace text NOT NULL,
    resource jsonb NOT NULL,
    dimension text,
    subject text,
    valid_from timestamptz NOT NULL DEFAULT clock_timestamp(),
    valid_until bigint,
    confirmed_by text NOT NULL DEFAULT session_user,
    PRIMARY KEY (cluster, uid, version),
    FOREIGN KEY (directory_uid, directory_revision) REFERENCES agw_directory_history
);
REVOKE ALL ON agw_directory_resources, agw_directory_mappings FROM PUBLIC;

CREATE OR REPLACE FUNCTION agw_directory_map(
    store text, org text, space text, cluster_id text, ids text[],
    dim text, person text, until_epoch bigint, confirmed jsonb DEFAULT NULL
) RETURNS jsonb LANGUAGE plpgsql SECURITY DEFINER SET search_path FROM CURRENT AS $$
DECLARE
    directory agw_directory_current%ROWTYPE;
    prior agw_directory_mappings%ROWTYPE;
    item text;
    identity_data jsonb;
    lease timestamptz;
    earliest timestamptz;
    effective timestamptz;
    preview jsonb;
    changes jsonb := '[]';
    conflict boolean := false;
BEGIN
    IF store IS DISTINCT FROM current_schema() OR org IS NULL OR space IS NULL
        OR cluster_id IS NULL OR coalesce(cardinality(ids),0) NOT BETWEEN 1 AND 100
        OR cardinality(ids) <> (SELECT count(DISTINCT v) FROM unnest(ids) v)
        OR (dim IS NULL AND (person IS NOT NULL OR until_epoch IS NOT NULL)) THEN
        RAISE EXCEPTION 'Invalid mapping request';
    END IF;
    -- Serialize competing confirmations with directory changes. Each item
    -- carries the version the operator reviewed, even after a release.
    SELECT * INTO STRICT directory FROM agw_directory_current FOR UPDATE;
    -- A retired workspace can release its own mappings but cannot create new ones.
    IF (dim IS NOT NULL AND NOT EXISTS (SELECT FROM agw_directory_workspaces WHERE organization=org AND id=space))
        OR (person IS NOT NULL AND NOT EXISTS (
            SELECT FROM agw_directory_members m JOIN agw_directory_users u ON u.id=m.subject
            WHERE m.organization=org AND m.subject=person AND NOT u.suspended)) THEN
        RAISE EXCEPTION 'Inactive directory target';
    END IF;
    FOR item IN SELECT unnest(ids) ORDER BY 1 LOOP
        SELECT * INTO prior FROM agw_directory_mappings
            WHERE cluster=cluster_id AND uid=item ORDER BY version DESC LIMIT 1;
        IF prior.dimension IS NOT NULL AND
           ((prior.directory_uid,prior.organization,prior.workspace) <> (directory.uid,org,space)
            OR NOT EXISTS (SELECT FROM agw_directory_history h
                WHERE (h.uid,h.revision)=(prior.directory_uid,prior.directory_revision)
                  AND h.document->>'issuer'=directory.issuer)) THEN
            conflict := true;
            changes := changes || jsonb_build_object('uid',item,'conflict',true);
            CONTINUE;
        END IF;
        IF dim IS NULL THEN
            IF prior.dimension IS NULL THEN RAISE EXCEPTION 'No mapping to release'; END IF;
            identity_data := prior.resource;
        ELSE
            SELECT to_jsonb(r)-'observed_until'-'dimensions', observed_until INTO identity_data, lease
              FROM agw_directory_resources r WHERE cluster=cluster_id AND uid=item
              AND observed_until>clock_timestamp() AND dim=ANY(dimensions) FOR SHARE;
            IF NOT FOUND THEN RAISE EXCEPTION 'Resource or dimension unavailable'; END IF;
            earliest := least(earliest,lease);
        END IF;
        changes := changes || jsonb_build_object(
            'resource',identity_data,'version',coalesce(prior.version,0)+1,
            'before',CASE WHEN prior.dimension IS NOT NULL THEN jsonb_build_object(
                'dimension',prior.dimension,'subject',prior.subject,'until',prior.valid_until) END);
    END LOOP;
    -- A later item may have blocked on a refresh past an earlier item's lease.
    effective := clock_timestamp();
    IF earliest <= effective THEN RAISE EXCEPTION 'Resource or dimension unavailable'; END IF;
    IF until_epoch IS NOT NULL AND until_epoch <= extract(epoch FROM effective) THEN
        RAISE EXCEPTION 'Mapping already expired';
    END IF;
    preview := jsonb_build_object('directory',directory.uid,'revision',directory.revision,
        'organization',org,'workspace',space,'cluster',cluster_id,'dimension',dim,
        'subject',person,'until',until_epoch,'conflict',conflict,'changes',changes);
    IF confirmed IS NULL THEN RETURN preview; END IF;
    IF conflict OR confirmed <> preview THEN
        RAISE EXCEPTION 'Mapping conflict or stale preview' USING ERRCODE='40001';
    END IF;
    INSERT INTO agw_directory_mappings
        (cluster,uid,version,directory_uid,directory_revision,organization,workspace,resource,dimension,subject,valid_until,valid_from,confirmed_by)
        SELECT cluster_id, change#>>'{resource,uid}', (change->>'version')::bigint,
               directory.uid,directory.revision,org,space,change->'resource',dim,person,until_epoch,effective,
               coalesce(nullif(current_setting('agw_directory.actor', true),''),session_user)
          FROM jsonb_array_elements(changes) change;
    RETURN preview;
END $$;
REVOKE EXECUTE ON FUNCTION agw_directory_map FROM PUBLIC;
\ir resolution.sql
\ir mapping_page.sql
COMMIT;
