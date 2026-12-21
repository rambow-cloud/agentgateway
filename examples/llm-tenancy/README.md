# Scoped LLM keys

This standalone example limits model discovery and invocation on the LLM router.
Keep the management UI and configuration API accessible only to trusted operators.
They manage all memberships and can read the entire configuration.

## Try it

Set the upstream `OPENAI_API_KEY` and start the gateway with a writable copy of the example.

```sh
config=$(mktemp)
cp examples/llm-tenancy/config.yaml "$config"
cargo run -- -f "$config"
```

The example starts with no local credentials. In **API Keys → New scoped LLM key**,
choose a membership and enter a key name. Copy the generated secret into a local
`CLIENT_KEY` variable. Use a separate key for each workspace.

```sh
curl -fsS http://localhost:4000/v1/models -H "Authorization: Bearer $CLIENT_KEY"
```

| Organization | Workspace | User | Returned model IDs |
| --- | --- | --- | --- |
| acme | engineering | alice | team/fast, team/large |
| acme | engineering | bob | team/fast |
| acme | support | alice | team/fast |
| example | engineering | alice | team/large |

With Bob's key, the following request returns HTTP 403 before contacting the provider.

```sh
curl -i http://localhost:4000/v1/chat/completions \
  -H "Authorization: Bearer $CLIENT_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"team/large","messages":[{"role":"user","content":"Hello"}]}'
```

## Configuration and revocation

Enable `llm.policies.tenancy` together with strict API key authentication.
Each entry under `llm.policies.apiKey.keys` must include a scope like this one.

```yaml
scope: {organization: acme, workspace: engineering, user: alice}
```

The gateway resolves the full tuple from the authenticated key. Request headers
cannot switch memberships. CEL policies on this router can use
`apiKey.tenant.organization`, `apiKey.tenant.workspace` and `apiKey.tenant.user`.
The metadata field `tenant` is reserved on scoped keys. Global keys cannot access
this router. Other listeners and policies retain their own authentication rules.

Organizations and workspaces accept exact names or the usual API key wildcard
patterns. Users list exact public model names. All three lists are required.
A key's optional `allowedModels` can narrow the intersection further. For
virtual models the public alias is checked. Operators control its upstream targets.

To revoke model access, set the user's `allowedModels` to `[]` and verify the reload.
To revoke authentication, delete the user's scoped keys. Remove those keys before
or together with the membership. A dangling scope fails validation and the previous
valid configuration can remain active.

This policy does not partition administrative data, logs, budgets, MCP servers or
direct AI backend routes. Do not grant untrusted users access to those surfaces.

See [PostgreSQL and a managed tenant baseline](postgres/README.md) for multiple replicas and Kubernetes.
