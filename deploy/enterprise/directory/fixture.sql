INSERT INTO agw_config_resources (kind,id,created_at,updated_at,value_json) VALUES
('rbac.directory','default',now(),now(), '{
 "issuer":"https://idp.example",
 "users":[{"id":"u","name":"Alice"},{"id":"v","name":"Alice"}],
 "suspended":["v"],
 "organizations":[
  {"id":"a","name":"A","admins":["u"],"members":["u","v"],"allowedModels":["fast"]},
  {"id":"b","name":"B","admins":[],"members":["u"],"allowedModels":[]}
 ],
 "workspaces":[
  {"organization":"a","id":"one","name":"Ops","allowedModels":["fast"]},
  {"organization":"b","id":"one","name":"Ops","allowedModels":[]}
 ],
 "bindings":[
  {"scope":{"organization":"a","workspace":"one","user":"u"},"role":"workspaceAdmin","allowedModels":["fast"]},
  {"scope":{"organization":"b","workspace":"one","user":"u"},"role":"viewer","allowedModels":[],"expiresAt":12345}
 ],
 "groups":[{"organization":"a","id":"g","name":"Finance","kind":"group","members":["v"],
            "grants":[{"workspace":"one","role":"developer","allowedModels":["fast"]}]}]
}');
