//! Read-only inventory. Named backends have no editable provider resource.
use axum::http::{Uri, uri::Authority};
use serde_json::{Value, json};

use super::{AuthorizationContext, ConfigResourceKind, PreparedResource, UiConfigResource};

fn endpoint(raw: &Value, priority: usize) -> Option<Value> {
	let text = raw.as_str()?;
	let authority = if text.contains("://") {
		let uri = text.parse::<Uri>().ok()?;
		if !matches!(uri.scheme_str(), Some("http" | "https")) {
			return None;
		}
		uri.into_parts().authority?
	} else {
		text.parse::<Authority>().ok()?
	};
	if authority.as_str().contains('@') {
		return None;
	}
	Some(json!({"host":authority.host(), "port":authority.port_u16(), "priority":priority}))
}

fn endpoints(backend: &Value) -> Vec<Value> {
	let mut out = Vec::new();
	out.extend(endpoint(&backend["host"], 0));
	let ai = &backend["ai"];
	out.extend(endpoint(&ai["hostOverride"], 0));
	if let Some(groups) = ai["groups"].as_array() {
		for (priority, group) in groups.iter().enumerate() {
			for p in group["providers"].as_array().into_iter().flatten() {
				out.extend(endpoint(&p["hostOverride"], priority));
			}
		}
	}
	for target in backend["mcp"]["targets"].as_array().into_iter().flatten() {
		for transport in ["sse", "mcp", "openapi"] {
			let spec = &target[transport];
			if let Some(mut item) = endpoint(&spec["host"], 0) {
				item["protocol"] = json!(transport);
				if let Some(port) = spec["port"].as_u64() {
					item["port"] = json!(port);
				}
				out.push(item);
			}
		}
	}
	out
}

pub(super) fn append_backends(
	rows: &mut Vec<UiConfigResource>,
	config: &Value,
	auth: &AuthorizationContext,
) {
	// A scoped provider grant must never unlock an identically named file backend.
	if auth
		.permissions
		.as_ref()
		.is_some_and(|p| !p.permits_route("/api/config", true))
	{
		return;
	}
	for b in config["backends"].as_array().into_iter().flatten() {
		let Some(name) = b["name"].as_str() else {
			continue;
		};
		let Some(kind) = ["host", "ai", "mcp", "aws", "internal", "dynamic"]
			.into_iter()
			.find(|k| b.get(*k).is_some())
		else {
			continue;
		};
		let kind = if kind == "host" { "static" } else { kind };
		let mut row = UiConfigResource::from(PreparedResource {
			kind: ConfigResourceKind::LlmProvider,
			id: name.to_owned(),
			value: json!({"type":kind, "name":name, "endpoints":endpoints(b)}),
		});
		row.resource_kind = Some("Backend");
		rows.push(row);
	}
}

#[cfg(test)]
mod tests {
	use super::*;

	#[test]
	fn destination_projection() {
		let config = json!({"backends":[
			{"name":"chat","host":"chat.invalid:443","policies":{"auth":"private"}},
			{"name":"ai","ai":{"groups":[{"providers":[{"hostOverride":"one.test:80"}]},{"providers":[{"hostOverride":"[::1]:8080"}]}]}},
			{"name":"tools","mcp":{"targets":[
				{"stdio":{"cmd":"private","env":{"TOKEN":"private"}}},
				{"mcp":{"host":"https://tools.invalid/private?token=private"}},
				{"sse":{"host":"https://user:private@tools.invalid"}},
				{"openapi":{"host":"other.test","port":8000,"path":"/private"}}
			]}},
			{"name":"dyn","dynamic":{"target":"private"}}
		]});
		let mut rows = vec![];
		append_backends(&mut rows, &config, &AuthorizationContext::default());
		let out = serde_json::to_value(rows).unwrap();
		assert_eq!(out.as_array().unwrap().len(), 4);
		assert_eq!(out[0]["value"]["endpoints"][0]["port"], 443);
		assert_eq!(out[1]["value"]["endpoints"][1]["priority"], 1);
		assert_eq!(out[2]["value"]["endpoints"][0]["host"], "tools.invalid");
		assert_eq!(out[2]["value"]["endpoints"][1]["port"], 8000);
		assert!(!out.to_string().contains("private"));
	}
}
