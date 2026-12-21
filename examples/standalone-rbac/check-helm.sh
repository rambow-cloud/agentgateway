#!/usr/bin/env bash
set -euo pipefail
identity=${1:-}
if [[ -n $identity ]]; then
  identity="$(realpath "$identity")"
  : "${GATEWAY_IMAGE:?set GATEWAY_IMAGE to the complete image reference}"
fi
cd "$(dirname "$0")/../.."
chart=controller/install/helm/agentgateway-standalone
values=examples/standalone-rbac/values.yaml
args=(-f "$values")
if [[ -n $identity ]]; then
  args+=(-f "$identity" --set-string "image=$GATEWAY_IMAGE")
fi
helm lint "$chart" "${args[@]}"
rendered=$(mktemp)
trap 'rm -f "$rendered"' EXIT
helm template standalone-rbac "$chart" "${args[@]}" >"$rendered"
python3 - "$rendered" "$identity" "${GATEWAY_IMAGE:-}" <<'PY'
from pathlib import Path
import sys
import yaml

items = [doc for doc in yaml.safe_load_all(Path(sys.argv[1]).read_text()) if doc]
config, = [item for item in items if item['kind'] == 'ConfigMap']
expected = yaml.safe_load(Path("examples/standalone-rbac/config.yaml").read_text())
if sys.argv[2]:
    rbac = yaml.safe_load(Path(sys.argv[2]).read_text())['config']['config']['rbac']
    assert rbac.get('issuer') and rbac.get('admins')
    expected['config']['rbac'] = rbac
assert yaml.safe_load(config["data"]["config.yaml"]) == expected
services = [item["spec"] for item in items if item['kind'] == 'Service']
assert len(services) == 1 and services[0]['type'] == 'ClusterIP'
assert [p['targetPort'] for p in services[0]['ports']] == [4000]
deployment, = [item["spec"] for item in items if item['kind'] == 'Deployment']
assert deployment['replicas'] == 2
container = deployment['template']['spec']['containers'][0]
if sys.argv[2]:
    assert container['image'] == sys.argv[3]
env = {e['name']:e for e in container['env']}
assert env['ADMIN_ADDR']['value'] == '127.0.0.1:15000'
assert all('secretKeyRef' in env[k]['valueFrom'] for k in ['DATABASE_URL','OPENAI_API_KEY'])
assert any(v['mountPath'] == '/config' and v['readOnly'] for v in container['volumeMounts'])
print('Two replicas, matching hybrid baseline, loopback-only admin and no management Service')
PY
