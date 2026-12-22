BEGIN;
CREATE ROLE usage_lookup;
GRANT EXECUTE ON FUNCTION agw_directory_resolve TO usage_lookup;
CREATE FUNCTION pg_temp.lookup() RETURNS jsonb LANGUAGE sql AS $$
    SELECT agw_directory_resolve('public','east','1','gateway.networking.k8s.io/v1','HTTPRoute','red','chat')
$$;
DO $$
DECLARE
    routes jsonb := '[{"uid":"1","api_version":"gateway.networking.k8s.io/v1","kind":"HTTPRoute","namespace":"red","name":"chat"}]';
    ticket uuid;
    draft jsonb;
    first_version jsonb;
    action text;
BEGIN
    ticket := agw_directory_scan('public','east');
    PERFORM agw_directory_observe('public','east',agw_directory_scan('public','east'),routes,'{costCenter}');
    BEGIN
        PERFORM agw_directory_observe('public','east',ticket,'[]','{}');
        RAISE EXCEPTION 'Out of order snapshot accepted';
    EXCEPTION WHEN raise_exception THEN
        IF SQLERRM <> 'Stale observation' THEN RAISE; END IF;
    END;
    FOREACH action IN ARRAY ARRAY['expired','release','removed','lease','dimension','recreated'] LOOP
        draft := agw_directory_map('public','a','one','east','{1}','costCenter','u',NULL);
        PERFORM agw_directory_map('public','a','one','east','{1}','costCenter','u',NULL,draft);
        first_version := pg_temp.lookup();
        ASSERT first_version->>'subject'='u' AND first_version->>'organization'='a';
        ASSERT first_version->>'version'=draft#>>'{changes,0,version}';
        ASSERT agw_directory_resolve('public','east','1','gateway.networking.k8s.io/v1','HTTPRoute','blue','chat') IS NULL;
        ASSERT agw_directory_resolve('public','west','1','gateway.networking.k8s.io/v1','HTTPRoute','red','chat') IS NULL;
        UPDATE agw_directory_users SET suspended=true WHERE id='u';
        ASSERT pg_temp.lookup() IS NULL;
        UPDATE agw_directory_users SET suspended=false WHERE id='u';
        PERFORM agw_directory_observe('public','east',agw_directory_scan('public','east'),routes,'{costCenter}');
        ASSERT pg_temp.lookup()=first_version;
        CASE action
        WHEN 'expired' THEN
            UPDATE agw_directory_mappings SET valid_until=1 WHERE version=(first_version->>'version')::bigint;
        WHEN 'release' THEN
            draft := agw_directory_map('public','a','one','east','{1}',NULL,NULL,NULL);
            PERFORM agw_directory_map('public','a','one','east','{1}',NULL,NULL,NULL,draft);
        WHEN 'removed' THEN
            PERFORM agw_directory_observe('public','east',agw_directory_scan('public','east'),'[]','{}');
        WHEN 'lease' THEN
            UPDATE agw_directory_resources SET observed_until=now();
        WHEN 'dimension' THEN
            PERFORM agw_directory_observe('public','east',agw_directory_scan('public','east'),routes,'{}');
        WHEN 'recreated' THEN
            PERFORM agw_directory_observe('public','east',agw_directory_scan('public','east'),
                jsonb_set(routes,'{0,uid}','"2"'),'{costCenter}');
            ASSERT agw_directory_resolve('public','east','2','gateway.networking.k8s.io/v1','HTTPRoute','red','chat') IS NULL;
        END CASE;
        ASSERT pg_temp.lookup() IS NULL;
        PERFORM agw_directory_observe('public','east',agw_directory_scan('public','east'),routes,'{costCenter}');
        ASSERT pg_temp.lookup() IS NULL;
    END LOOP;
    ASSERT (SELECT count(*)=7 FROM agw_directory_mappings);
    UPDATE agw_config_resources SET revision=revision+1, value_json=jsonb_set(value_json,'{issuer}','"https://next.example"');
    draft := agw_directory_mapping_page('public','https://next.example','u',0,'east',true);
    ASSERT draft#>>'{resources,0,conflict}'='true' AND draft#>'{resources,0,assignment}'='null'::jsonb;
    draft := agw_directory_map('public','a','one','east','{1}',NULL,NULL,NULL);
    ASSERT draft->>'conflict'='true' AND NOT (draft#>'{changes,0}') ? 'before';
    BEGIN
        PERFORM agw_directory_map('public','a','one','east','{1}',NULL,NULL,NULL,draft);
        RAISE EXCEPTION 'Released a previous issuer mapping';
    EXCEPTION WHEN serialization_failure THEN NULL;
    END;
END $$;
SET LOCAL ROLE usage_lookup;
DO $$
BEGIN
    ASSERT pg_temp.lookup() IS NULL;
    BEGIN
        PERFORM agw_directory_scan('public','east');
        RAISE EXCEPTION 'Usage lookup could modify inventory';
    EXCEPTION WHEN insufficient_privilege THEN NULL;
    END;
END $$;
ROLLBACK;
