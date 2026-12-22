-- A backend connection may call the page function but cannot read raw profiles.
BEGIN;
CREATE ROLE directory_reader;
GRANT EXECUTE ON FUNCTION agw_directory_page TO directory_reader;
GRANT EXECUTE ON FUNCTION agw_directory_session_page TO directory_reader;
SET LOCAL ROLE directory_reader;
DO $$
DECLARE
    page jsonb;
BEGIN
    ASSERT NOT has_table_privilege('agw_directory_history','SELECT');
    ASSERT NOT has_function_privilege('agw_directory_profile(text,jsonb,jsonb)','EXECUTE');
    ASSERT agw_directory_page(current_schema(),'wrong','u','members','','','',25,0) IS NULL;
    ASSERT agw_directory_page(current_schema(),'https://idp.example','v','members','','','',25,0) IS NULL;
    ASSERT agw_directory_page('second','https://idp.example','u','members','','','',25,0) IS NULL;
    page := agw_directory_page(current_schema(),'https://idp.example','u','members','a','','ali',1,1);
    ASSERT page->>'total'='2' AND page#>>'{items,0,id}'='v';
    page := agw_directory_page(current_schema(),'https://idp.example','u','members','b','v','',25,0);
    ASSERT page='{"total":0,"items":[]}'::jsonb;
    page := agw_directory_page(current_schema(),'https://idp.example','u','workspaces','','','OPS',25,0);
    ASSERT page->>'total'='1' AND page#>>'{items,0,organization}'='a';
END $$;
RESET ROLE;
UPDATE agw_config_resources SET revision=revision+1, value_json=value_json-'suspended';
DO $$
BEGIN
    ASSERT agw_directory_page(current_schema(),'https://idp.example','v','workspaces','','','',25,0)->>'total'='1';
    ASSERT agw_directory_page(current_schema(),'https://idp.example','v','organizations','b','','',25,0)->>'total'='0';
END $$;
UPDATE agw_config_resources SET revision=revision+1, value_json=jsonb_set(value_json,'{exclusions}',
    '[{"user":"v","organization":"a","workspace":"one"}]');
DO $$
BEGIN
    ASSERT agw_directory_page(current_schema(),'https://idp.example','v','workspaces','','','',25,0)->>'total'='0';
END $$;
UPDATE agw_config_resources SET revision=revision+1,
    value_json=jsonb_set(value_json,'{revokedThrough}','{"u":123}');
SET LOCAL ROLE directory_reader;
DO $$
BEGIN
    ASSERT agw_directory_page(current_schema(),'https://idp.example','u','members','a','','',25,0) IS NULL;
    ASSERT agw_directory_session_page(current_schema(),'https://idp.example','u','members','a','','',25,0,123) IS NULL;
    ASSERT agw_directory_session_page(current_schema(),'https://idp.example','u','members','a','','',25,0,9999999999) IS NULL;
    ASSERT agw_directory_session_page(current_schema(),'https://idp.example','u','members','a','','',25,0,124)->>'total'='2';
END $$;
ROLLBACK;
