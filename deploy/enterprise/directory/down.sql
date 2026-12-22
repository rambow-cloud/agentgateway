-- Keep source and history. Reapplying up.sql reconstructs the current projection.
BEGIN;
\ir scope.sql
LOCK TABLE agw_config_resources IN SHARE ROW EXCLUSIVE MODE;
DROP TRIGGER IF EXISTS agw_directory_remove ON agw_config_resources;
DROP TRIGGER IF EXISTS agw_directory_write ON agw_config_resources;
DROP TRIGGER IF EXISTS agw_directory_clear ON agw_config_resources;
DROP FUNCTION IF EXISTS agw_directory_mapping_page(text,text,text,bigint,text,boolean);
DROP FUNCTION IF EXISTS agw_directory_resolve(text,text,text,text,text,text,text);
DROP FUNCTION IF EXISTS agw_directory_observe(text,text,uuid,jsonb,text[]);
DROP FUNCTION IF EXISTS agw_directory_scan(text,text);
DROP FUNCTION IF EXISTS agw_directory_map(text,text,text,text,text[],text,text,bigint,jsonb);
DROP FUNCTION IF EXISTS agw_directory_sync();
DROP FUNCTION IF EXISTS agw_directory_project();
DROP FUNCTION IF EXISTS agw_directory_page;
DROP FUNCTION IF EXISTS agw_directory_session_page;
DROP FUNCTION IF EXISTS agw_directory_profile(text,jsonb,jsonb);
DROP TABLE IF EXISTS agw_directory_bindings, agw_directory_members, agw_directory_workspaces,
    agw_directory_organizations, agw_directory_users, agw_directory_current;
COMMIT;
