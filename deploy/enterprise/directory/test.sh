#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
db=$(docker run -d --rm --network none -e POSTGRES_HOST_AUTH_METHOD=trust postgres:17-alpine)
trap 'docker stop "$db" >/dev/null' EXIT
for _ in {1..60}; do
    docker exec "$db" pg_isready -h 127.0.0.1 -q -U postgres && break
    sleep 1
done
docker exec "$db" mkdir /tmp/directory
for file in *.sql; do docker cp "$file" "$db":/tmp/directory/; done
sql() { docker exec -i -w /tmp/directory "$db" psql -XqAt -U postgres -v ON_ERROR_STOP=1 -v VERBOSITY=terse; }
cat ../../../crates/agentgateway/src/config_store/postgres_migrations/*.sql fixture.sql | sql
source_row() { sql <<<"SELECT row_to_json(r) FROM agw_config_resources r"; }
for problem in 'duplicate workspace name' 'missing organization member'; do
    if [[ "$problem" == 'duplicate workspace name' ]]; then
        sql <<<"UPDATE agw_config_resources SET value_json=jsonb_set(value_json,'{workspaces,1}',value_json#>'{workspaces,0}' || '{\"id\":\"two\"}');"
    else
        sql <<<"UPDATE agw_config_resources SET value_json=jsonb_set(value_json,'{organizations,1,members}','[]');"
    fi
    invalid=$(source_row)
    [[ "$(sql <check.sql)" == "$problem|"* ]]
    if error=$(sql <up.sql 2>&1); then exit 1; fi
    [[ "$error" == *'violates unique constraint'* || "$error" == *'violates foreign key constraint'* ]]
    [[ "$invalid" == "$(source_row)" ]]
    [[ -z "$(sql <<<"SELECT to_regclass('agw_directory_members')")" ]]
    sql <<<"DELETE FROM agw_config_resources"
    sql <fixture.sql
done
sql <<'SQL'
UPDATE agw_config_resources SET value_json=jsonb_set(jsonb_set(jsonb_set(
    value_json,'{groups,0,members,0}','"ghost"'),'{groups,0,grants,0,workspace}','"gone"'),'{suspended,0}','"absent"');
SQL
[[ "$(sql <check.sql)" == 'missing group member in g|a|ghost
missing group workspace in g|a|gone
missing suspended user||absent' ]]
if error=$(sql <up.sql 2>&1); then exit 1; fi
[[ "$error" == *'Orphaned suspension'* ]]
sql <<<"DELETE FROM agw_config_resources"
sql <fixture.sql
original=$(source_row)
[[ -z "$(sql <check.sql)" ]]
sql <up.sql
sql <up.sql
sql <page_test.sql
sql <profiles_test.sql
sql <mappings.sql
sql <mappings.sql
sql <mappings_test.sql
sql <resolution_test.sql
# Hold the last row until the first row's lease expires during confirmation.
sql <<'SQL'
INSERT INTO agw_directory_resources(cluster,uid,api_version,kind,namespace,name,dimensions,observed_until)
SELECT 'east',id,'v1','Namespace','',id,'{costCenter}',now()+interval '1 hour'
FROM unnest(ARRAY['first','last']) id;
SQL
args="'public','a','one','east','{first,last}','costCenter',NULL,NULL"
draft=$(sql <<<"SELECT agw_directory_map($args)")
hold_last() {
sql >/dev/null <<'SQL' &
BEGIN;
SELECT uid FROM agw_directory_resources WHERE uid='last' FOR UPDATE;
SET application_name='mapping-hold';
SELECT pg_sleep(4);
COMMIT;
SQL
locker=$!
for _ in {1..30}; do
    holding=$(sql <<<"SELECT count(*) FROM pg_stat_activity WHERE application_name='mapping-hold' AND wait_event='PgSleep'")
    [[ "$holding" == 1 ]] && break
    sleep 0.05
done
[[ "$holding" == 1 ]]
}
hold_last
if result=$(sql 2>&1 <<SQL
UPDATE agw_directory_resources SET observed_until=clock_timestamp()+interval '1 second' WHERE uid='first';
SELECT agw_directory_map($args, '$draft');
SQL
); then exit 1; fi
wait "$locker"
[[ "$result" == *'Resource or dimension unavailable'* ]]
[[ "$(sql <<<"SELECT count(*) FROM agw_directory_mappings")" == 0 ]]
# A delayed refresh cannot resurrect an interrupted registration.
sql >/dev/null <<SQL
UPDATE agw_directory_resources SET observed_until=clock_timestamp()+interval '1 hour';
SELECT agw_directory_map($args, '$draft');
SQL
hold_last
sql >/dev/null <<'SQL'
UPDATE agw_directory_resources SET observed_until=clock_timestamp()+interval '1 second' WHERE uid='first';
SELECT agw_directory_observe('public','east',agw_directory_scan('public','east'),
    (SELECT jsonb_agg(r ORDER BY uid) FROM agw_directory_resources r),'{costCenter}');
SQL
wait "$locker"
[[ "$(sql <<<"SELECT agw_directory_resolve('public','east','first','v1','Namespace','','first') IS NULL")" == t ]]
[[ "$(sql <<<"SELECT agw_directory_resolve('public','east','last','v1','Namespace','','last') IS NOT NULL")" == t ]]
[[ "$original" == "$(source_row)" ]]
sql <<<"CREATE SCHEMA second"
for script in check.sql up.sql down.sql; do
    if error=$(sql <<<"SET search_path=second,public;
        \i $script" 2>&1); then exit 1; fi
    [[ "$error" == *'No configuration store in the current schema'* ]]
done
{
    echo 'SET search_path=second,public;'
    cat ../../../crates/agentgateway/src/config_store/postgres_migrations/*.sql
    printf '\\i up.sql\n\\i down.sql\n\\i down.sql\n'
} | sql
[[ "$(sql <<<"SELECT count(*) FROM agw_directory_users")" == 2 ]]
sql <<'SQL'
DO $$
BEGIN
    ASSERT (SELECT count(*)=1 FROM agw_directory_history);
    ASSERT (SELECT count(*)=2 FROM agw_directory_organizations);
    ASSERT (SELECT count(*)=2 FROM agw_directory_workspaces);
    ASSERT (SELECT suspended FROM agw_directory_users WHERE id='v');
    ASSERT (SELECT count(*)=3 FROM agw_directory_members);
    ASSERT (SELECT admin AND member FROM agw_directory_members WHERE organization='a' AND subject='u');
    ASSERT (SELECT NOT admin FROM agw_directory_members WHERE organization='b' AND subject='u');
    ASSERT (SELECT count(*)=2 FROM agw_directory_bindings);
    ASSERT (SELECT role='viewer' AND expires_at=12345 FROM agw_directory_bindings WHERE organization='b');
    ASSERT (SELECT role='workspaceAdmin' AND allowed_models='["fast"]' FROM agw_directory_bindings WHERE organization='a');
    BEGIN
        UPDATE agw_config_resources SET revision=revision+1, value_json=jsonb_set(value_json,'{organizations,1,members}','[]');
        RAISE EXCEPTION 'accepted orphan';
    EXCEPTION WHEN foreign_key_violation THEN NULL;
    END;
    UPDATE agw_config_resources SET revision=revision+1, value_json=value_json #- '{bindings,1}';
    ASSERT (SELECT count(*)=1 FROM agw_directory_bindings);
    ASSERT (SELECT count(*)=2 FROM agw_directory_history);
    ASSERT (SELECT document#>>'{bindings,1,role}'='viewer' FROM agw_directory_history WHERE revision=1);
END $$;
SQL
before=$(source_row)
sql <down.sql
[[ "$before" == "$(source_row)" ]]
sql <up.sql
[[ "$(sql <<<"SELECT count(*) FROM agw_directory_bindings")" == 1 ]]
sql <<<"UPDATE agw_config_resources SET revision=revision+1, deleted_at=now()"
[[ "$(sql <<<"SELECT count(*) FROM agw_directory_members")" == 0 ]]
[[ "$(sql <<<"SELECT count(*) FROM agw_directory_history")" == 3 ]]
# A concurrent directory replacement must never authorize a stale session.
sql <mappings.sql
sql >/dev/null <<'SQL'
UPDATE agw_config_resources SET revision=revision+1, deleted_at=NULL;
SQL
sql >/dev/null <<'SQL' &
BEGIN;
UPDATE agw_config_resources SET revision=revision+1, value_json=jsonb_set(value_json,'{organizations,0,admins}','[]');
SET application_name='mapping-revoke';
SELECT pg_sleep(4);
COMMIT;
SQL
locker=$!
for _ in {1..30}; do
    holding=$(sql <<<"SELECT count(*) FROM pg_stat_activity WHERE application_name='mapping-revoke' AND wait_event='PgSleep'")
    [[ "$holding" == 1 ]] && break
    sleep 0.05
done
[[ "$holding" == 1 ]]
for mode in true false; do
    ( [[ "$(sql <<<"SELECT agw_directory_mapping_page('public','https://idp.example','u',0,'east',$mode) IS NULL")" == t ]] ) &
    readers+=("$!")
done
wait "$locker"
for pid in "${readers[@]}"; do wait "$pid"; done
echo "Directory upgrade, rejection, replay and rollback passed"
