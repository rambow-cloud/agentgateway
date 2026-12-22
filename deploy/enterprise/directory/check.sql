-- Read-only upgrade report. Scope diagnostics to the store's active directory.
WITH source AS (
    SELECT value_json doc FROM agw_config_resources
    WHERE kind='rbac.directory' AND id='default' AND deleted_at IS NULL
), orgs AS (
    SELECT o->>'id' org, o->>'name' name, o FROM source, jsonb_array_elements(doc->'organizations') o
), users AS (
    SELECT u->>'id' subject FROM source, jsonb_array_elements(doc->'users') u
), spaces AS (
    SELECT w->>'organization' org, w->>'id' ws, w->>'name' name
    FROM source, jsonb_array_elements(doc->'workspaces') w
), people AS (
    SELECT DISTINCT org, subject FROM orgs,
        jsonb_array_elements_text((o->'members') || (o->'admins')) m(subject)
), bindings AS (
    SELECT b#>>'{scope,organization}' org, b#>>'{scope,workspace}' ws, b#>>'{scope,user}' subject
    FROM source, jsonb_array_elements(doc->'bindings') b
)
SELECT 'duplicate organization name' problem, NULL organization, name item FROM orgs GROUP BY name HAVING count(*)>1
UNION ALL SELECT 'duplicate workspace name', org, name FROM spaces GROUP BY org, name HAVING count(*)>1
UNION ALL SELECT 'missing organization', org, ws FROM spaces WHERE NOT EXISTS (SELECT FROM orgs WHERE orgs.org=spaces.org)
UNION ALL SELECT 'missing person', org, subject FROM people WHERE NOT EXISTS (SELECT FROM users WHERE users.subject=people.subject)
UNION ALL SELECT 'missing workspace', org, ws FROM bindings b WHERE NOT EXISTS (SELECT FROM spaces s WHERE (s.org,s.ws)=(b.org,b.ws))
UNION ALL SELECT 'missing organization member', org, subject FROM bindings b WHERE NOT EXISTS (SELECT FROM people p WHERE (p.org,p.subject)=(b.org,b.subject))
ORDER BY 1,2,3;
