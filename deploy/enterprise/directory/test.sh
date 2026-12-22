#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
db=$(docker run -d --rm --network none -e POSTGRES_HOST_AUTH_METHOD=trust postgres:17-alpine)
trap 'docker stop "$db" >/dev/null' EXIT
for _ in {1..60}; do
    docker exec "$db" pg_isready -h 127.0.0.1 -q -U postgres && break
    sleep 1
done
sql() { docker exec -i "$db" psql -XqAt -U postgres -v ON_ERROR_STOP=1 -v VERBOSITY=terse; }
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
original=$(source_row)
[[ -z "$(sql <check.sql)" ]]
sql <up.sql
sql <up.sql
[[ "$original" == "$(source_row)" ]]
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
echo "Directory upgrade, rejection, replay and rollback passed"
