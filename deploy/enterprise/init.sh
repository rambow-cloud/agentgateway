#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
umask 077
if [[ -e .env ]]; then
  echo 'Existing .env left intact. Keep the database password and OIDC session key.' >&2
  exit 0
fi
password=$(openssl rand -hex 18)
hash=$(printf '%s\n' "$password" | docker run --rm -i httpd:2.4-alpine htpasswd -niB -C 10 admin | cut -d: -f2)
[[ $hash == '$2'* ]]
set -o noclobber
cat >.env <<ENV
GATEWAY_IMAGE=${GATEWAY_IMAGE:-local/agentgateway:local-dev}
POSTGRES_PASSWORD=$(openssl rand -hex 24)
OIDC_CLIENT_SECRET=$(openssl rand -hex 32)
OIDC_COOKIE_SECRET=$(openssl rand -hex 32)
ADMIN_PASSWORD=$password
ADMIN_HASH='$hash'
OPENAI_API_KEY=unused
ENV
echo 'Created .env. Sign in as admin@example.test using ADMIN_PASSWORD from this private file.'
