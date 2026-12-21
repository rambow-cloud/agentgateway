#!/usr/bin/env bash
# One isolated lab namespace, one route. No public exposure is enabled here.
set -euo pipefail
cd "$(dirname "$0")"
ns=${1:?Usage: attach-route.sh NAMESPACE}
k() { kubectl --namespace "$ns" "$@"; }
k get networkpolicy isolate-ingress -o json | jq -e '
  .spec.podSelector.matchLabels["gateway.networking.k8s.io/gateway-name"] == "ingress" and
  (.spec.policyTypes | index("Ingress") != null) and ((.spec.ingress // []) | length == 0)' >/dev/null
resource=enterpriseagentgatewaypolicy.enterprise.agentgateway.dev/chat
owner=$(k get "$resource" -o jsonpath='{.metadata.uid}')
k wait --for=create agentgatewaypolicy.agentgateway.dev/agw-access-chat --timeout=90s
k get agentgatewaypolicy.agentgateway.dev/agw-access-chat -o json | jq -e --arg owner "$owner" '
  any(.metadata.ownerReferences[]; .controller and .uid==$owner) and
  any(.spec.targetRefs[]; .kind=="HTTPRoute" and .name=="chat" and .group=="gateway.networking.k8s.io") and
  .spec.traffic.apiKeyAuthentication.mode=="Strict" and
  .spec.traffic.apiKeyAuthentication.secretRef.name=="agw-access-chat" and
  .spec.traffic.authorization.action=="Require" and
  (.spec.traffic.authorization.policy.matchExpressions | length > 0)' >/dev/null
k apply -f chat-route.yaml
k wait --for=condition=Ready "$resource" --timeout=180s
echo 'Keep ingress isolated until the negative and positive probes pass.'
