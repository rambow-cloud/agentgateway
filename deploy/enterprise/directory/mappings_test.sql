BEGIN;
CREATE ROLE mapping_operator;
GRANT EXECUTE ON FUNCTION agw_directory_map TO mapping_operator;
INSERT INTO agw_directory_resources(cluster,uid,api_version,kind,namespace,name,dimensions,observed_until)
VALUES ('east','1','v1','Namespace','','red','{costCenter}',now()+interval '1 hour'),
       ('east','2','v1','Namespace','','blue','{costCenter}',now()+interval '1 hour'),
       ('west','3','v1','Namespace','','red','{costCenter}',now()+interval '1 hour'),
       ('east','4','gateway.networking.k8s.io/v1','HTTPRoute','red','chat','{costCenter}',now()-interval '1 minute');
SET LOCAL ROLE mapping_operator;
DO $$
DECLARE
    draft jsonb;
    other jsonb;
    missing text;
BEGIN
    BEGIN
        PERFORM * FROM agw_directory_resources;
        RAISE EXCEPTION 'Operator has direct table privileges';
    EXCEPTION WHEN insufficient_privilege THEN NULL;
    END;
    draft := agw_directory_map('public','a','one','east','{2,1}','costCenter','u',NULL);
    ASSERT draft#>>'{changes,0,resource,name}'='red';
    ASSERT draft#>>'{changes,1,resource,name}'='blue';
    ASSERT draft#>>'{changes,0,version}'='1';
    PERFORM agw_directory_map('public','a','one','east','{1,2}','costCenter','u',NULL,draft);
    BEGIN
        PERFORM agw_directory_map('public','a','one','east','{1,2}','costCenter','u',NULL,draft);
        RAISE EXCEPTION 'Stale preview accepted';
    EXCEPTION WHEN serialization_failure THEN NULL;
    END;
    other := agw_directory_map('public','b','one','east','{1}','costCenter',NULL,NULL);
    ASSERT other->>'conflict'='true' AND NOT (other#>'{changes,0}') ? 'before';
    BEGIN
        PERFORM agw_directory_map('public','b','one','east','{1}','costCenter',NULL,NULL,other);
        RAISE EXCEPTION 'Conflicting assignment accepted';
    EXCEPTION WHEN serialization_failure THEN NULL;
    END;
    other := agw_directory_map('public','b','one','west','{3}','costCenter',NULL,NULL);
    PERFORM agw_directory_map('public','b','one','west','{3}','costCenter',NULL,NULL,other);
    FOREACH missing IN ARRAY ARRAY['4','absent'] LOOP
        BEGIN
            PERFORM agw_directory_map('public','a','one','east',ARRAY['1',missing],'costCenter',NULL,NULL);
            RAISE EXCEPTION 'Unavailable resource accepted';
        EXCEPTION WHEN raise_exception THEN
            IF SQLERRM <> 'Resource or dimension unavailable' THEN RAISE; END IF;
        END;
    END LOOP;
    BEGIN
        PERFORM agw_directory_map('public','a','one','east','{1}','costCenter','v',NULL);
        RAISE EXCEPTION 'Suspended subject accepted';
    EXCEPTION WHEN raise_exception THEN
        IF SQLERRM <> 'Inactive directory target' THEN RAISE; END IF;
    END;
    draft := agw_directory_map('public','a','one','east','{1}',NULL,NULL,NULL);
    PERFORM agw_directory_map('public','a','one','east','{1}',NULL,NULL,NULL,draft);
END $$;
RESET ROLE;
DO $$
BEGIN
    ASSERT agw_directory_mapping_page('public','https://wrong','u',0,'east',false) IS NULL;
    ASSERT agw_directory_mapping_page('public','https://idp.example','v',0,'east',true) IS NULL;
    ASSERT agw_directory_mapping_page('public','https://idp.example','u',0,'east',true)#>>'{workspaces,0,organization}'='a';
    ASSERT (SELECT count(*)=4 FROM agw_directory_mappings);
    ASSERT (SELECT count(*)=2 FROM agw_directory_mappings WHERE resource->>'name'='red' AND version=1);
    ASSERT (SELECT subject='u' FROM agw_directory_mappings WHERE uid='1' AND version=1);
    ASSERT (SELECT dimension IS NULL FROM agw_directory_mappings WHERE uid='1' AND version=2);
END $$;
-- Archive a workspace after a mapping has been confirmed. Only the
-- original identity can release it, and it cannot obtain a new assignment.
DELETE FROM agw_directory_bindings WHERE organization='a';
DELETE FROM agw_directory_workspaces WHERE organization='a';
SET LOCAL ROLE mapping_operator;
DO $$
DECLARE
    draft jsonb;
BEGIN
    draft := agw_directory_map('public','b','one','east','{2}',NULL,NULL,NULL);
    ASSERT draft->>'conflict'='true';
    BEGIN
        PERFORM agw_directory_map('public',NULL,'one','east','{2}',NULL,NULL,NULL);
        RAISE EXCEPTION 'Missing owner accepted';
    EXCEPTION WHEN raise_exception THEN
        IF SQLERRM <> 'Invalid mapping request' THEN RAISE; END IF;
    END;
    draft := agw_directory_map('public','a','one','east','{2}',NULL,NULL,NULL);
    ASSERT draft#>>'{changes,0,version}'='2';
    PERFORM agw_directory_map('public','a','one','east','{2}',NULL,NULL,NULL,draft);
    BEGIN
        PERFORM agw_directory_map('public','a','one','east','{2}','costCenter',NULL,NULL);
        RAISE EXCEPTION 'Retired workspace accepted';
    EXCEPTION WHEN raise_exception THEN
        IF SQLERRM <> 'Inactive directory target' THEN RAISE; END IF;
    END;
    draft := agw_directory_map('public','b','one','east','{2}','costCenter',NULL,NULL);
    ASSERT draft#>>'{changes,0,version}'='3' AND draft->>'conflict'='false';
    PERFORM agw_directory_map('public','b','one','east','{2}','costCenter',NULL,NULL,draft);
END $$;
ROLLBACK;
