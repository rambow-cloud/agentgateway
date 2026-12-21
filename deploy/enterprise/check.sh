#!/usr/bin/env bash
# Run with the local Compose Dex service healthy for OIDC discovery.
set -euo pipefail
cd "$(dirname "$0")/../.."
export GATEWAY_IMAGE=local/agentgateway:local-dev
export POSTGRES_PASSWORD=test ADMIN_HASH=unused OIDC_COOKIE_SECRET
OIDC_COOKIE_SECRET=$(openssl rand -hex 32)
export OIDC_CLIENT_SECRET=unused ADMIN_SUBJECT=admin OIDC_CLIENT_ID=gateway OPENAI_API_KEY=unused
export OIDC_ISSUER=http://localhost:5556/dex OIDC_REDIRECT=http://localhost:4100/oauth/callback
export DATABASE_URL=postgresql://localhost/gateway
for file in compose compose.external; do
  docker compose --env-file /dev/null -f "deploy/enterprise/$file.yaml" config --quiet
done
chart=controller/install/helm
helm template agw-crds "$chart/agentgateway-crds" >/dev/null
helm template agw "$chart/agentgateway" --set image.registry=local --set image.tag=local-dev --set controller.image.repository=agentgateway-controller >/dev/null
helm lint "$chart/agentgateway-enterprise" --set image=local/agentgateway-enterprise:local-dev
helm template access "$chart/agentgateway-enterprise" --include-crds --set image=local/agentgateway-enterprise:local-dev --set 'imagePullSecrets[0].name=ghcr' >/dev/null
for file in gateway external; do
  "${AGENTGATEWAY_BIN:-target/enterprise/agentgateway}" -f "deploy/enterprise/$file.yaml" --validate-only
done
if [[ -n ${KUBE_CHECK_NAMESPACE:-} ]]; then
  kubectl -n "$KUBE_CHECK_NAMESPACE" apply --dry-run=server --server-side --validate=strict \
    -f examples/kubernetes-enterprise/resources.yaml \
    -f deploy/enterprise/gateway-api.yaml -f deploy/enterprise/chat-route.yaml
fi
