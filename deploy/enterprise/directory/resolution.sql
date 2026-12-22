-- Included by mappings.sql. A newer scan fences off an older replica,
-- even if the older Kubernetes list finishes last.
CREATE TABLE IF NOT EXISTS agw_directory_scans (
    cluster text PRIMARY KEY CHECK (octet_length(cluster) BETWEEN 1 AND 128),
    token uuid,
    deadline timestamptz NOT NULL
);
REVOKE ALL ON agw_directory_scans FROM PUBLIC;

CREATE OR REPLACE FUNCTION agw_directory_scan(store text, cluster_id text)
RETURNS uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path FROM CURRENT AS $$
DECLARE
    ticket uuid;
BEGIN
    IF store IS DISTINCT FROM current_schema() THEN RAISE EXCEPTION 'Wrong store'; END IF;
    INSERT INTO agw_directory_scans VALUES (cluster_id,gen_random_uuid(),clock_timestamp()+interval '60 seconds')
        ON CONFLICT (cluster) DO UPDATE SET token=excluded.token, deadline=excluded.deadline
        RETURNING token INTO ticket;
    RETURN ticket;
END $$;
REVOKE EXECUTE ON FUNCTION agw_directory_scan FROM PUBLIC;

CREATE OR REPLACE FUNCTION agw_directory_observe(
    store text, cluster_id text, ticket uuid, inventory jsonb, declared text[]
) RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path FROM CURRENT AS $$
DECLARE
    expires timestamptz;
    earliest timestamptz;
BEGIN
    IF store IS DISTINCT FROM current_schema() OR jsonb_typeof(inventory) IS DISTINCT FROM 'array'
        OR declared IS NULL OR array_position(declared,NULL) IS NOT NULL
        OR declared && ARRAY['model','provider',''] THEN
        RAISE EXCEPTION 'Invalid observation';
    END IF;
    UPDATE agw_directory_scans SET token=NULL WHERE cluster=cluster_id AND token=ticket
        RETURNING deadline INTO expires;
    IF NOT FOUND THEN RAISE EXCEPTION 'Stale observation'; END IF;
    -- Block confirmations while replacing a snapshot. Keep registrations
    -- only for uninterrupted identities with all previous dimensions.
    PERFORM FROM agw_directory_current FOR SHARE;
    PERFORM FROM agw_directory_resources WHERE cluster=cluster_id ORDER BY uid FOR UPDATE;
    DELETE FROM agw_directory_resources r WHERE r.cluster=cluster_id AND (
        r.observed_until<=clock_timestamp() OR
        NOT r.dimensions <@ declared OR NOT EXISTS (
            SELECT FROM jsonb_to_recordset(inventory) i(uid text, api_version text, kind text, namespace text, name text)
            WHERE (r.uid,r.api_version,r.kind,r.namespace,r.name)=(i.uid,i.api_version,i.kind,i.namespace,i.name)
        ));
    SELECT min(observed_until) INTO earliest FROM agw_directory_resources WHERE cluster=cluster_id;
    INSERT INTO agw_directory_resources (cluster,uid,api_version,kind,namespace,name,dimensions,observed_until)
        SELECT cluster_id,i.uid,i.api_version,i.kind,i.namespace,i.name,declared,expires
        FROM jsonb_to_recordset(inventory) i(uid text, api_version text, kind text, namespace text, name text)
        ON CONFLICT (cluster,uid) DO UPDATE SET dimensions=declared,observed_until=expires;
    IF least(expires,earliest)<=clock_timestamp() THEN RAISE EXCEPTION 'Expired observation'; END IF;
END $$;
REVOKE EXECUTE ON FUNCTION agw_directory_observe FROM PUBLIC;

-- Return at most one assignment. Never search older versions when the
-- newest version is a release, expired or no longer in the live projection.
CREATE OR REPLACE FUNCTION agw_directory_resolve(
    store text, cluster_id text, resource_uid text, api text, resource_kind text, ns text, resource_name text
) RETURNS jsonb LANGUAGE sql SECURITY DEFINER SET search_path FROM CURRENT AS $$
    SELECT jsonb_build_object('directory',d.uid,'revision',m.directory_revision,
        'organization',m.organization,'workspace',m.workspace,'subject',m.subject,
        'dimension',m.dimension,'version',m.version)
    FROM agw_directory_resources r
    JOIN LATERAL (
        SELECT * FROM agw_directory_mappings x WHERE x.cluster=r.cluster AND x.uid=r.uid
            ORDER BY version DESC LIMIT 1
    ) m ON m.resource=to_jsonb(r)-'observed_until'-'dimensions'
    JOIN agw_directory_current d ON d.uid=m.directory_uid
    JOIN agw_directory_history h ON (h.uid,h.revision)=(m.directory_uid,m.directory_revision)
    JOIN agw_directory_workspaces w ON (w.organization,w.id)=(m.organization,m.workspace)
    WHERE store=current_schema() AND (r.cluster,r.uid,r.api_version,r.kind,r.namespace,r.name)
        =(cluster_id,resource_uid,api,resource_kind,ns,resource_name)
        AND d.issuer=h.document->>'issuer' AND r.observed_until>clock_timestamp()
        AND m.dimension=ANY(r.dimensions) AND m.valid_from<=clock_timestamp()
        AND (m.valid_until IS NULL OR m.valid_until>extract(epoch FROM clock_timestamp()))
        AND (m.subject IS NULL OR EXISTS (
            SELECT FROM agw_directory_members b JOIN agw_directory_users u ON u.id=b.subject
            WHERE b.organization=m.organization AND b.subject=m.subject AND NOT u.suspended
        ))
$$;
REVOKE EXECUTE ON FUNCTION agw_directory_resolve FROM PUBLIC;
