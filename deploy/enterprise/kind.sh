#!/usr/bin/env bash
# Disposable kind cluster only. Never apply the fixtures to a caller's context.
set -euo pipefail
cd "$(dirname "$0")/../.."
prefix=${IMAGE_PREFIX:-local}
tag=${IMAGE_TAG:-local-dev}
work=$(mktemp -d)
export KUBECONFIG="$work/config"
cluster=agw-${work##*.}
cluster=${cluster,,}
trap 'rm -rf "$work"' EXIT
tools/kind create cluster --name "$cluster" --image kindest/node:v1.37.0 --wait 120s
cleanup() {
  if [[ $? != 0 ]]; then
    kubectl get pods,pvc,svc -A || true
    kubectl -n red logs deployment/ingress --tail=30 || true
    kubectl -n agw-system logs deployment/agw-agentgateway --tail=20 || true
    kubectl -n red get events --sort-by=.lastTimestamp | tail -30 || true
    kubectl -n red get agentgatewaypolicy,enterpriseagentgatewaypolicy -o json | jq '.items[].status' || true
  fi
  if [[ -n ${forward:-} ]]; then kill "$forward" || true; fi
  tools/kind delete cluster --name "$cluster"
  rm -rf "$work"
}
trap cleanup EXIT
tools/kind load docker-image --name "$cluster" "$prefix/agentgateway:$tag" \
  "$prefix/agentgateway-controller:$tag" "$prefix/agentgateway-enterprise:$tag"

chart=controller/install/helm
kubectl apply --server-side -f "$(go list -m -f '{{.Dir}}' sigs.k8s.io/gateway-api)/config/crd/standard"
helm install agw-crds "$chart/agentgateway-crds" -n agw-system --create-namespace --wait
helm install agw "$chart/agentgateway" -n agw-system --wait \
  --set-string image.registry="$prefix",image.tag="$tag",controller.image.repository=agentgateway-controller
kubectl wait --for=condition=Accepted gatewayclass/agentgateway --timeout=120s
helm install access "$chart/agentgateway-enterprise" -n red --create-namespace --wait \
  --set-string image="$prefix/agentgateway-enterprise:$tag"

k() { kubectl -n red "$@"; }
k run db --image=postgres:17-alpine --env=POSTGRES_PASSWORD=lab --port=5432 --expose
k run provider --image=python:3.13-alpine --port=9234 --expose --command -- python -c '
from http.server import BaseHTTPRequestHandler, HTTPServer
class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(b"""{"id":"chatcmpl-lab","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":90,"completion_tokens":20,"total_tokens":110}}""")
HTTPServer(("",9234),Handler).serve_forever()'
k wait --for=condition=Ready pod/db pod/provider --timeout=120s
k create secret generic chat-runtime --from-literal=DATABASE_URL=postgresql://postgres:lab@db:5432/postgres
k create secret generic chat-provider --from-literal=Authorization=unused
sed '/^    provider:$/a\      host: provider.red.svc.cluster.local\n      port: 9234' deploy/enterprise/gateway-api.yaml | k apply -f -
k wait --for=create deploy/ingress --timeout=120s
k rollout status deploy/ingress --timeout=180s
k wait --for=jsonpath='{.status.phase}'=Bound pvc/chat-outbox --timeout=60s
key=$(openssl rand -hex 32)
hash=$(printf %s "$key" | sha256sum | cut -d' ' -f1)
sed "s/sha256:0\{64\}/sha256:$hash/" examples/kubernetes-enterprise/resources.yaml | k apply -f -
deploy/enterprise/attach-route.sh red
forward_to() {
  if [[ -n ${forward:-} ]]; then kill "$forward" 2>/dev/null || true; wait "$forward" || true; fi
  : >"$work/forward"
  kubectl -n red port-forward --address 127.0.0.1 "svc/$1" ":${2:-8080}" >"$work/forward" &
  forward=$!
  for _ in {1..30}; do
    port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "$work/forward")
    if [[ -n $port ]]; then return; fi
    sleep 1
  done
  return 1
}
# Enable the optional UI without changing the running reconciler.
test -z "$(k get deploy access-ui --ignore-not-found -o name)"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost \
  -addext subjectAltName=IP:127.0.0.1 -keyout "$work/key" -out "$work/crt" 2>/dev/null
k create secret tls ui-tls --key="$work/key" --cert="$work/crt"
helm upgrade access "$chart/agentgateway-enterprise" -n red --reuse-values --wait \
  --set ui.enabled=true,ui.features.costManagement=true,tlsSecret=ui-tls
test "$(k auth can-i get secrets --as=system:serviceaccount:red:access-ui)" = no
test "$(k auth can-i create tokenreviews --as=system:serviceaccount:red:access-access)" = no
forward_to access-ui 443
ui="https://127.0.0.1:$port"
curl --cacert "$work/crt" -fsS "$ui/ui/traffic/policies" | grep -q '<base href="/ui/">'
test "$(curl --cacert "$work/crt" -sS -o /dev/null -w '%{http_code}' "$ui/api/session")" = 403
forward_to ingress
probe() {
  local status
  for _ in {1..30}; do
    status=$(curl -s --max-time 5 -o "$work/result" -w '%{http_code}' \
      -H "Authorization: Bearer $1" -H 'Content-Type: application/json' \
      -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"ping"}]}' \
      "http://127.0.0.1:$port/v1/chat/completions") || status=000
    if [[ $status =~ $2 ]]; then echo "HTTP $status"; return; fi
    if [[ $status == 2?? ]]; then break; fi
    sleep 1
  done
  echo "Expected $2, got $status" >&2
  return 1
}
probe invalid '^(401|403)$'
probe "$key" '^200$'
jq -e '.choices[0].message.content=="hello"' "$work/result"
sql() { k exec db -- psql -U postgres -Atc "$1"; }
settled() {
  for _ in {1..30}; do
    if sql "SELECT gateway,sum(tokens) FROM agw_charges JOIN agw_usage_events ON event_id=id
      WHERE organization='red' AND workspace='chat' AND principal='alice' GROUP BY gateway ORDER BY gateway" |
        diff -u <(printf '%s\n' "$@") -; then return; fi
    sleep 1
  done
  return 1
}
settled 'red-ingress|110'

# A second Gateway has a separate identity, network isolation and outbox PVC.
# Only the database Secret and provider are shared.
sed -e '/^kind: AgentgatewayBackend/,$d' -e 's/ingress$/ingress-ha/' \
  -e 's/chat-outbox/chat-outbox-ha/g' -e 's/^  name: chat-runtime$/  name: chat-runtime-ha/' \
  -e 's/^      name: chat-runtime$/      name: chat-runtime-ha/' deploy/enterprise/gateway-api.yaml |
  sed '$d' | k apply -f -
k wait --for=create deploy/ingress-ha --timeout=120s
k rollout status deploy/ingress-ha --timeout=180s
k wait --for=jsonpath='{.status.phase}'=Bound pvc/chat-outbox-ha --timeout=60s
k patch httproute chat --type=json -p='[{"op":"add","path":"/spec/parentRefs/-","value":{"name":"ingress-ha"}}]'
forward_to ingress-ha
probe invalid '^(401|403)$'
probe "$key" '^200$'
settled 'red-ingress|110' 'red-ingress-ha|110'

# Keep reservations online, force settlement to fail, then replace one Pod.
sql 'ALTER TABLE agw_charges ADD CONSTRAINT offline CHECK(false) NOT VALID'
probe "$key" '^200$'
forward_to ingress
probe "$key" '^200$'
gateway_pod() {
  k get pods -l "gateway.networking.k8s.io/gateway-name=$1" -o json |
    jq -er --arg pvc "$2" '
      select(.items | length == 1) | .items[0] |
      select(any(.status.conditions[]; .type=="Ready" and .status=="True")) |
      select(any(.spec.volumes[]; .name=="usage" and .persistentVolumeClaim.claimName==$pvc)) |
      select(any(.spec.containers[].volumeMounts[]?; .name=="usage" and .mountPath=="/var/lib/agentgateway")) |
      [.metadata.name,.metadata.uid] | @tsv'
}
gateway_pod ingress chat-outbox
old=$(gateway_pod ingress-ha chat-outbox-ha)
k delete pod "${old%%$'\t'*}" --timeout=120s
k rollout status deployment/ingress-ha --timeout=180s
new=$(gateway_pod ingress-ha chat-outbox-ha)
[[ ${old#*$'\t'} != "${new#*$'\t'}" ]]
sql 'ALTER TABLE agw_charges DROP CONSTRAINT offline'
settled 'red-ingress|220' 'red-ingress-ha|220'

# Retained routes still enforce authorization while both controllers are down.
controller=deployment/agw-agentgateway
pods=$(kubectl -n agw-system get pods -o name)
operator=$(k get pods -l app.kubernetes.io/name=access-access -o name)
kubectl -n agw-system scale "$controller" --replicas=0
k scale deploy/access-access --replicas=0
kubectl -n agw-system wait --for=delete "$pods" --timeout=120s
k wait --for=delete "$operator" --timeout=120s
probe invalid '^(401|403)$'
probe "$key" '^200$'
kubectl -n agw-system scale "$controller" --replicas=1
k scale deploy/access-access --replicas=1
kubectl -n agw-system rollout status "$controller" --timeout=120s
k rollout status deploy/access-access --timeout=120s
forward_to ingress-ha
probe "$key" '^200$'
settled 'red-ingress|330' 'red-ingress-ha|330'
# Ready=False records the companion decision, not the native controller's
# reconciliation after reconnect. Check both parents at the deny generation.
revoked_at=$SECONDS
k delete enterpriseagentgatewayrolebinding engineers
k wait --for=jsonpath='{.status.conditions[0].reason}'=MissingRoleBinding enterpriseagentgatewaypolicy/chat --timeout=60s
for attempt in {1..60}; do
  if k get agentgatewaypolicy agw-access-chat -o json | jq -e '
    .metadata.generation as $current |
    .spec.traffic.authorization.policy.matchExpressions == ["false"] and
    ([.status.ancestors[]? | select(.controllerName=="agentgateway.dev/agentgateway"
      and any(.conditions[]?; .observedGeneration==$current and .type=="Accepted"))
      | .ancestorRef.name] | sort == ["ingress","ingress-ha"])' >/dev/null; then break; fi
  if [[ $attempt == 60 ]]; then exit 1; fi
  sleep 1
done
probe "$key" '^(401|403)$'
forward_to ingress
probe "$key" '^(401|403)$'
echo "Both gateways denied the revoked credential within $((SECONDS-revoked_at))s"
