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
: >"$work/forward"
kubectl -n red port-forward --address 127.0.0.1 svc/ingress :8080 >"$work/forward" &
forward=$!
for _ in {1..30}; do
  port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "$work/forward")
  [[ -n $port ]] && break
  sleep 1
done
[[ -n $port ]]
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
for attempt in {1..30}; do
  if k exec db -- psql -U postgres -Atc "SELECT sum(tokens) FROM agw_charges JOIN agw_usage_events ON event_id=id
  WHERE organization='red' AND workspace='chat' AND principal='alice'" | grep -x 110; then break; fi
  if [[ $attempt == 30 ]]; then exit 1; fi
  sleep 1
done
k delete enterpriseagentgatewayrolebinding engineers
k wait --for=condition=Ready=false enterpriseagentgatewaypolicy/chat --timeout=60s
probe "$key" '^(401|403)$'
