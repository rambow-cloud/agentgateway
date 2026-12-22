-- The UI adapter additionally checks the Kubernetes watch scope, per-route
-- grants and global role. Lock the directory before validating a writer's
-- session so that membership cannot change between the check and confirmation.
CREATE OR REPLACE FUNCTION agw_directory_mapping_page(
    store text, issuer_id text, actor text, token_iat bigint, cluster_id text, writing boolean
) RETURNS jsonb LANGUAGE plpgsql SECURITY DEFINER SET search_path FROM CURRENT AS $$
DECLARE
    result jsonb;
BEGIN
    IF writing THEN
        PERFORM FROM agw_directory_current FOR UPDATE;
    ELSE
        PERFORM FROM agw_directory_current FOR SHARE;
    END IF;
    -- The projection may delete and recreate this row while we wait.
    IF NOT FOUND THEN RETURN NULL; END IF;
    IF agw_directory_session_page(store::name,issuer_id,actor,'organizations','','','',1,0,token_iat) IS NULL THEN
        RETURN NULL;
    END IF;
    WITH mine AS (
        SELECT organization FROM agw_directory_members WHERE subject=actor AND admin
    ), spaces AS (
        SELECT w.organization,w.id,w.name FROM agw_directory_workspaces w JOIN mine USING (organization)
    ), latest AS (
        SELECT DISTINCT ON (uid) * FROM agw_directory_mappings
        WHERE cluster=cluster_id ORDER BY uid,version DESC
    ), owned AS (
        SELECT m.* FROM latest m JOIN agw_directory_current c ON c.uid=m.directory_uid
        JOIN agw_directory_history h ON (h.uid,h.revision)=(m.directory_uid,m.directory_revision)
        JOIN mine USING (organization) WHERE m.dimension IS NOT NULL AND h.document->>'issuer'=c.issuer
    ), inventory AS (
        SELECT r.uid,r.namespace,r.name,r.dimensions,r.observed_until>clock_timestamp() available
        FROM agw_directory_resources r WHERE r.cluster=cluster_id
            AND r.api_version='gateway.networking.k8s.io/v1' AND r.kind='HTTPRoute'
        UNION ALL
        SELECT m.uid,m.resource->>'namespace',m.resource->>'name','{}'::text[],false FROM owned m
        WHERE m.resource->>'kind'='HTTPRoute' AND m.resource->>'api_version'='gateway.networking.k8s.io/v1'
          AND NOT EXISTS (SELECT FROM agw_directory_resources r WHERE r.cluster=cluster_id AND r.uid=m.uid)
    ), rows AS (
        SELECT i.*, (l.dimension IS NOT NULL AND m.uid IS NULL) conflict,
            CASE WHEN m.uid IS NOT NULL THEN jsonb_build_object(
                'organization',m.organization,'workspace',m.workspace,'version',m.version,
                'subject',m.subject,'dimension',m.dimension,'until',m.valid_until,
                'resolved',agw_directory_resolve(store,cluster_id,i.uid,'gateway.networking.k8s.io/v1',
                    'HTTPRoute',i.namespace,i.name) IS NOT NULL) END assignment
        FROM inventory i LEFT JOIN latest l USING(uid) LEFT JOIN owned m USING(uid)
    )
    SELECT jsonb_build_object(
        'workspaces',coalesce((SELECT jsonb_agg(s ORDER BY organization,id) FROM spaces s),'[]'),
        'resources',coalesce((SELECT jsonb_agg(r ORDER BY namespace,name,uid) FROM rows r),'[]')
    ) INTO result WHERE EXISTS (SELECT FROM mine);
    IF writing AND result IS NOT NULL THEN
        PERFORM set_config('agw_directory.actor', actor, true);
    END IF;
    RETURN result;
END $$;
REVOKE EXECUTE ON FUNCTION agw_directory_mapping_page FROM PUBLIC;
