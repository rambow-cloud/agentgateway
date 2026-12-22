//! Standalone management policy. Traffic roles and the legacy directory have
//! separate subjects and are never used as implicit management grants.
use std::collections::HashSet;
use std::sync::Arc;

use anyhow::ensure;
use serde::{Deserialize, Serialize};

use crate::cel::{Executor, Expression, Value};

#[derive(Debug, Clone, Deserialize, Serialize)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(deny_unknown_fields)]
pub(crate) struct LocalRbacConfig {
	/// Coarse permits all authenticated users. Fine-grained enforces policies.
	#[serde(default)]
	mode: LocalRbacMode,
	#[serde(default)]
	policies: Vec<Policy>,
}

#[derive(Debug, Clone, Default, Deserialize, Serialize, PartialEq)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(rename_all = "kebab-case")]
enum LocalRbacMode {
	#[default]
	Coarse,
	FineGrained,
}

#[derive(Debug, Clone, Deserialize, Serialize)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(deny_unknown_fields)]
struct Policy {
	name: String,
	subjects: Vec<SubjectSelector>,
	preset: Option<Preset>,
	#[serde(default)]
	grants: Vec<Grant>,
}

#[derive(Debug, Clone, Deserialize, Serialize)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(rename_all = "camelCase")]
enum SubjectSelector {
	User(String),
	Group(String),
	Expression(Arc<Expression>),
}

#[derive(Debug, Clone, Copy, Deserialize, Serialize)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(rename_all = "kebab-case")]
enum Preset {
	Admin,
	Viewer,
	SelfService,
}

#[derive(Debug, Clone, Deserialize, Serialize)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(deny_unknown_fields)]
struct Grant {
	#[cfg_attr(feature = "schema", schemars(schema_with = "resource_schema"))]
	resource: String,
	access: Access,
	scope: Option<Scope>,
}

#[derive(Debug, Clone, Copy, Deserialize, Serialize, PartialEq, Eq, PartialOrd, Ord)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(rename_all = "camelCase")]
pub(super) enum Access {
	View,
	Propose,
	Manage,
}

#[derive(Debug, Clone, Deserialize, Serialize)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(deny_unknown_fields)]
struct Scope {
	names: Option<Vec<String>>,
	owner: Option<ScopeOwner>,
}

#[derive(Debug, Clone, Deserialize, Serialize)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
enum ScopeOwner {
	#[serde(rename = "self")]
	Caller,
}

#[derive(Debug)]
pub(crate) struct Rules {
	user: Expression,
	group: Expression,
	policies: Vec<Policy>,
}

fn resources() -> impl Iterator<Item = &'static str> {
	use crate::config_store::ConfigResourceKind as Kind;
	[
		"*",
		"llm.*",
		"mcp.*",
		"traffic.*",
		"config",
		"logs",
		"analytics",
		"identity.settings",
		"session.key",
	]
	.into_iter()
	.chain(
		Kind::ALL
			.into_iter()
			.filter(|k| *k != Kind::UiSettings)
			.map(Kind::as_str),
	)
}

#[cfg(feature = "schema")]
fn resource_schema(_: &mut schemars::SchemaGenerator) -> schemars::Schema {
	schemars::json_schema!({"type":"string","enum":resources().collect::<Vec<_>>()})
}

fn covered(pattern: &str, resource: &str) -> bool {
	match pattern {
		"*" => true,
		"llm.*" | "mcp.*" | "traffic.*" => resource.starts_with(pattern.trim_end_matches('*')),
		_ => pattern == resource,
	}
}

impl LocalRbacConfig {
	pub(crate) fn compile(
		self,
		attributes: Option<&crate::RawStandardAttributes>,
	) -> anyhow::Result<Option<Arc<Rules>>> {
		let mut names = HashSet::new();
		for policy in &self.policies {
			ensure!(
				!policy.name.trim().is_empty() && names.insert(&policy.name),
				"rbac policy names must be unique and non-empty"
			);
			ensure!(
				!policy.subjects.is_empty() && (policy.preset.is_some() || !policy.grants.is_empty()),
				"rbac policy {} needs subjects and a preset or grants",
				policy.name
			);
			for grant in &policy.grants {
				let resource = grant.resource.as_str();
				ensure!(
					resources().any(|r| r == resource),
					"invalid rbac resource {resource}"
				);
				if self.mode == LocalRbacMode::FineGrained
					&& let Some(scope) = &grant.scope
				{
					ensure!(
						scope.owner.is_none()
							|| matches!(
								resource,
								"llm.apiKey" | "identity.apiKey" | "llm.budget" | "logs" | "analytics"
							),
						"owner not supported for {resource}"
					);
					ensure!(
						scope.names.is_none()
							|| !matches!(
								resource,
								"config"
									| "logs"
									| "analytics"
									| "modelCatalog"
									| "frontend.policy"
									| "session.key"
									| "*"
									| "llm.*"
									| "mcp.*"
							) && !resource.ends_with(".settings"),
						"names not supported for {resource}"
					);
				}
			}
		}
		if self.mode == LocalRbacMode::Coarse {
			return Ok(None);
		}
		// Only the reserved creator metadata is a trusted API key identity. Other
		// key metadata is user-editable and cannot supply the default groups.
		let user = attributes
			.and_then(|a| a.user.as_deref())
			.unwrap_or(r#"coalesce(apiKey["agentgateway.dev/owner"], jwt.email, jwt.sub, null)"#);
		let group = attributes
			.and_then(|a| a.group.as_deref())
			.unwrap_or("jwt.groups");
		Ok(Some(Arc::new(Rules {
			user: Expression::new_strict(user)?,
			group: Expression::new_strict(group)?,
			policies: self.policies,
		})))
	}
}

fn strings(value: &Value<'_>) -> Vec<String> {
	let one = |v: &Value<'_>| match v.always_materialize().as_ref() {
		Value::String(s) if !s.is_empty() => Some(s.to_string()),
		_ => None,
	};
	match value.always_materialize().as_ref() {
		Value::List(v) => v
			.as_ref()
			.iter()
			.map(one)
			.collect::<Option<Vec<_>>>()
			.unwrap_or_default(),
		scalar => one(scalar).into_iter().collect(),
	}
}

#[derive(Clone)]
pub(super) struct Permissions {
	pub user: Option<String>,
	groups: Vec<String>,
	grants: Vec<Grant>,
}

impl Rules {
	pub(super) fn resolve(&self, executor: &Executor<'_>) -> Permissions {
		let user = executor
			.eval(&self.user)
			.ok()
			.and_then(|v| match v.always_materialize().as_ref() {
				Value::String(s) if !s.is_empty() => Some(s.to_string()),
				_ => None,
			});
		let groups = executor
			.eval(&self.group)
			.map(|v| strings(&v))
			.unwrap_or_default();
		let mut grants = Vec::new();
		for policy in &self.policies {
			if !policy.subjects.iter().any(|s| match s {
				SubjectSelector::User(u) => user.as_ref() == Some(u),
				SubjectSelector::Group(g) => groups.contains(g),
				SubjectSelector::Expression(e) => executor.eval_bool(e),
			}) {
				continue;
			}
			let mut add = |resource: &str, access, own: bool| {
				grants.push(Grant {
					resource: resource.into(),
					access,
					scope: own.then_some(Scope {
						owner: Some(ScopeOwner::Caller),
						names: None,
					}),
				})
			};
			match policy.preset {
				Some(Preset::Admin) => add("*", Access::Manage, false),
				Some(Preset::Viewer) => add("viewer", Access::View, false),
				Some(Preset::SelfService) => {
					add("llm.apiKey", Access::Manage, true);
					for name in ["logs", "analytics", "llm.budget"] {
						add(name, Access::View, true)
					}
				},
				None => {},
			}
			grants.extend_from_slice(&policy.grants);
		}
		Permissions {
			user,
			groups,
			grants,
		}
	}
}

impl Permissions {
	pub(super) fn budget_owner(&self, value: &serde_json::Value) -> Option<&str> {
		let subject = value.get("subject")?;
		let user = self.user.as_deref()?;
		if user == "*" || subject.get("user")?.as_str()? != user {
			return None;
		}
		if let Some(group) = subject.get("group") {
			let group = group.as_str()?;
			if group == "*" || !self.groups.iter().any(|g| g == group) {
				return None;
			}
		}
		Some(user)
	}
	fn matches(&self, resource: &str, access: Access) -> impl Iterator<Item = &Grant> {
		self.grants.iter().filter(move |g| {
			g.access >= access
				&& (covered(&g.resource, resource) || (g.resource == "viewer" && resource != "config"))
		})
	}
	pub(super) fn allows(
		&self,
		resource: &str,
		access: Access,
		name: Option<&str>,
		owner: Option<&str>,
	) -> bool {
		self.matches(resource, access).any(|g| {
			g.scope.as_ref().is_none_or(|s| {
				(s.owner.is_none() || owner.is_some() && self.user.as_deref() == owner)
					&& s
						.names
						.as_ref()
						.is_none_or(|names| name.is_some_and(|n| names.iter().any(|v| v == n)))
			})
		})
	}
	// Name-scoped grants are validated against the submitted key at write time.
	pub(super) fn can_create_key(&self, resource: &str) -> bool {
		self.matches(resource, Access::Manage).any(|g| {
			g.scope.as_ref().is_none_or(|s| {
				(s.owner.is_none() || self.user.is_some()) && s.names.as_ref().is_none_or(|n| !n.is_empty())
			})
		})
	}
	pub(super) fn permits_route(&self, path: &str, read: bool) -> bool {
		use Access::*;
		let access = if read { View } else { Manage };
		match path {
			"/api/runtime" | "/api/auth/login" | "/api/cel" | "/cel" => true,
			"/api/config" | "/api/config/raw" | "/api/config/dimensions" => {
				self.allows("config", access, None, None)
			},
			"/api/config/resources" => read && !self.grants.is_empty(),
			"/api/logs/search" | "/api/logs/get" | "/api/logs/tail" => {
				self.allows("logs", View, None, self.user.as_deref())
			},
			"/api/logs/analytics/summary" => self.allows("analytics", View, None, self.user.as_deref()),
			"/api/budgets/reset" => !read && self.matches("llm.budget", Manage).next().is_some(),
			"/api/config/budget-window" | "/api/budgets/status" => {
				self.matches("llm.budget", View).next().is_some()
			},
			"/api/costs/models" | "/api/costs/catalog" | "/api/costs/refresh-base" => {
				self.allows("modelCatalog", access, None, None)
			},
			_ => path
				.strip_prefix("/api/config/resources/")
				.and_then(|p| p.split('/').next())
				.is_some_and(|kind| {
					super::parse_api_kind(kind).is_ok() && self.matches(kind, access).next().is_some()
				}),
		}
	}
}

#[cfg(test)]
mod tests {
	use super::*;
	use Access::*;
	use serde_json::json;
	fn with_claims(cfg: &str, groups: serde_json::Value) -> Permissions {
		let config: LocalRbacConfig = crate::yaml::from_str(cfg).unwrap();
		let rules = config.compile(None).unwrap().unwrap();
		let mut request = crate::http::Request::default();
		request.extensions_mut().insert(crate::http::jwt::Claims {
			inner: json!({"sub":"u","email":"alice@example.org","groups":groups})
				.as_object()
				.unwrap()
				.clone(),
			jwt: "fixture".into(),
		});
		rules.resolve(&Executor::new_request(&request))
	}

	const SAMPLE: &str = r#"
mode: fine-grained
policies:
- name: admins
  subjects: [{group: platform-admins}]
  preset: admin
- name: developers
  subjects: [{group: developers}]
  preset: self-service
- name: viewers
  subjects: [{group: auditors}]
  preset: viewer
- name: routes
  subjects:
  - expression: 'jwt.sub == "u"'
  grants:
  - resource: traffic.route
    access: manage
    scope:
      names: [public]
"#;

	#[tokio::test]
	async fn traffic_admin_is_not_a_management_grant() {
		let source = "roleBindings: [{roles: [admin], subjects: [{group: platform}]}]";
		crate::roles::with_file(source, async {
			let permissions = with_claims(
				r#"
mode: fine-grained
policies:
- name: administrators
  subjects: [{group: admin}]
  preset: admin
"#,
				json!(["platform"]),
			);
			assert!(!permissions.permits_route("/api/config/raw", true));
			assert!(!permissions.permits_route("/api/config/resources", true));
			Ok(())
		})
		.await
		.unwrap();
	}

	#[test]
	fn destination_inventory_requires_file_access() {
		let config = json!({"backends":[{"name":"same","host":"hidden.internal:8080"}]});
		for (group, count) in [("auditors", 0), ("platform-admins", 1)] {
			let permissions = with_claims(SAMPLE, json!(group));
			assert!(permissions.permits_route("/api/config/resources/llm.provider", true));
			let auth = super::super::AuthorizationContext {
				permissions: Some(permissions),
				..Default::default()
			};
			let mut rows = Vec::new();
			super::super::destinations::append_backends(&mut rows, &config, &auth);
			assert_eq!(rows.len(), count);
		}
	}

	#[test]
	fn presets_and_subject_union() {
		let self_service = with_claims(SAMPLE, json!(["other", "developers"]));
		assert_eq!(self_service.user.as_deref(), Some("alice@example.org"));
		for resource in ["llm.apiKey", "logs", "analytics", "llm.budget"] {
			assert!(self_service.allows(resource, View, None, Some("alice@example.org")));
			assert!(!self_service.allows(resource, View, None, Some("u")));
			assert_eq!(
				self_service.allows(resource, Manage, None, Some("alice@example.org")),
				resource == "llm.apiKey"
			);
		}
		assert!(self_service.allows("traffic.route", Manage, Some("public"), None));
		assert!(!self_service.allows("traffic.route", View, Some("private"), None));
		let admin = with_claims(SAMPLE, json!("platform-admins"));
		assert!(admin.permits_route("/api/config/raw", false));
		let viewer = with_claims(SAMPLE, json!("auditors"));
		assert!(viewer.permits_route("/api/config/resources/llm.apiKey", true));
		assert!(!viewer.permits_route("/api/config/resources/llm.apiKey", false));
		assert!(!viewer.permits_route("/api/config", true));
		for groups in [
			json!(["platform-admins", 2]),
			json!(["platform-admins", ""]),
			json!(null),
		] {
			assert!(!with_claims(SAMPLE, groups).permits_route("/api/config/raw", true));
		}
	}

	#[test]
	fn validate_scopes_only_when_enforced() {
		let invalid = SAMPLE.replace("traffic.route", "llm.*");
		let parse = |s: &str| {
			crate::yaml::from_str::<LocalRbacConfig>(s)
				.unwrap()
				.compile(None)
		};
		assert!(parse(&invalid).is_err());
		assert!(
			parse(&invalid.replace("fine-grained", "coarse"))
				.unwrap()
				.is_none()
		);
		assert!(parse(&SAMPLE.replace("traffic.route", "traffic.*")).is_ok());
		assert!(parse(&SAMPLE.replace("developers\n", "admins\n")).is_err());
		assert!(parse(&SAMPLE.replace("traffic.route", "rbac.directory")).is_err());
	}
	#[test]
	fn self_service_scope_is_checked_before_and_after_change() {
		let p = with_claims(SAMPLE, json!(["developers"]));
		let auth = super::super::AuthorizationContext {
			user: p.user.clone(),
			permissions: Some(p),
			..Default::default()
		};
		let mut filters = crate::telemetry::log_store::LogFilters::default();
		filters
			.attributes
			.insert("agentgateway.user".into(), json!("other"));
		auth.limit_logs("logs", &mut filters).unwrap();
		assert_eq!(filters.owner.as_deref(), Some("alice@example.org"));
		assert!(!filters.attributes.contains_key("agentgateway.user"));
		let mut key = crate::config_store::PreparedResource {
			kind: crate::config_store::ConfigResourceKind::LlmApiKey,
			id: "test".into(),
			value: json!({}),
		};
		auth.authorize_write(&mut key, "test", None).unwrap();
		let prev = key.value.clone();
		assert_eq!(
			prev["metadata"]["agentgateway.dev/owner"],
			"alice@example.org"
		);
		let other = json!({"metadata":{"agentgateway.dev/owner":"other"}});
		assert!(
			auth
				.authorize_write(&mut key, "test", Some(&other))
				.is_err()
		);
		key.value = json!({"scope":{"user":"other"}});
		assert!(auth.authorize_write(&mut key, "test", Some(&prev)).is_err());
	}
	#[test]
	fn personal_budgets_require_exact_user_and_optional_group() {
		use super::super::AuthorizationContext;
		use crate::config_store::{ConfigResourceKind::LlmBudget, PreparedResource};
		let auth = |config: &str| AuthorizationContext {
			permissions: Some(with_claims(config, json!(["developers", "finance"]))),
			..Default::default()
		};
		let viewer = auth(SAMPLE);
		let manager = auth(&SAMPLE.replace(
			"preset: self-service",
			"grants: [{resource: llm.budget, access: manage, scope: {owner: self}}]",
		));
		let own = json!({"name":"personal","subject":{"user":"alice@example.org"}});
		for (subject, allowed) in [
			(json!({"user":"alice@example.org"}), true),
			(json!({"user":"alice@example.org","group":"finance"}), true),
			(json!({"user":"alice@example.org","group":"other"}), false),
			(json!({"user":"bob","group":"finance"}), false),
			(json!({"user":"*"}), false),
			(json!({"group":"finance"}), false),
			(json!({}), false),
		] {
			let value = json!({"name":"personal","subject":subject});
			assert_eq!(viewer.allows(LlmBudget, "personal", &value, View), allowed);
			assert!(!viewer.allows(LlmBudget, "personal", &value, Manage));
			let mut edit = PreparedResource {
				kind: LlmBudget,
				id: "personal".into(),
				value: value.clone(),
			};
			assert_eq!(
				manager
					.authorize_write(&mut edit, "personal", Some(&own))
					.is_ok(),
				allowed
			);
			edit.value = own.clone();
			assert_eq!(
				manager
					.authorize_write(&mut edit, "personal", Some(&value))
					.is_ok(),
				allowed
			);
		}
	}

	#[test]
	fn scopes_use_config_names_and_keys_retain_creator() {
		use super::super::AuthorizationContext;
		use crate::config_store::{ConfigResourceKind::*, PreparedResource};
		for (resource, kind, id) in [
			("llm.model", LlmModel, "different"),
			("llm.budget", LlmBudget, "different"),
			("mcp.target", McpTarget, "/endpoint:public"),
			("mcp.policy", McpPolicy, "/endpoint:public"),
		] {
			let p = with_claims(&SAMPLE.replace("traffic.route", resource), json!([]));
			let auth = AuthorizationContext {
				user: p.user.clone(),
				permissions: Some(p),
				..Default::default()
			};
			let old = json!({"name":"public"});
			assert!(auth.allows(kind, id, &old, Manage));
			if kind != McpPolicy {
				assert!(!auth.allows(kind, "public", &json!({}), View));
				let mut edit = PreparedResource {
					kind,
					id: "public".into(),
					value: json!({"name":"private"}),
				};
				assert!(auth.authorize_write(&mut edit, id, Some(&old)).is_err());
			}
		}
		let p = with_claims(SAMPLE, json!("platform-admins"));
		let auth = AuthorizationContext {
			user: p.user.clone(),
			permissions: Some(p),
			..Default::default()
		};
		let mut key = PreparedResource {
			kind: LlmApiKey,
			id: "test".into(),
			value: json!({"scope":{"user":"member"}}),
		};
		auth.authorize_write(&mut key, "test", None).unwrap();
		assert_eq!(
			key.value["metadata"]["agentgateway.dev/owner"],
			"alice@example.org"
		);
		let previous = json!({"metadata":{"agentgateway.dev/owner":"prior"}});
		auth
			.authorize_write(&mut key, "test", Some(&previous))
			.unwrap();
		assert_eq!(key.value["metadata"]["agentgateway.dev/owner"], "prior");
		// Before enforcement, coarse and admin listener requests still preserve
		// the creator. Switching to self-service cannot transfer the key.
		let coarse = AuthorizationContext {
			user: Some("alice@example.org".into()),
			..Default::default()
		};
		let mut key = PreparedResource {
			kind: LlmApiKey,
			id: "created".into(),
			value: json!({"scope":{"user":"member"}}),
		};
		coarse.authorize_write(&mut key, "created", None).unwrap();
		let original = key.value.clone();
		AuthorizationContext::default()
			.authorize_write(&mut key, "created", Some(&original))
			.unwrap();
		assert_eq!(
			key.value["metadata"]["agentgateway.dev/owner"],
			"alice@example.org"
		);
		let p = with_claims(SAMPLE, json!("developers"));
		let personal = AuthorizationContext {
			permissions: Some(p),
			..Default::default()
		};
		assert!(personal.allows(LlmApiKey, "created", &key.value, View));
		let none = with_claims(&SAMPLE.replace("jwt.sub", "jwt.missing"), json!([]));
		assert!(none.permits_route("/api/cel", false));
		assert!(none.permits_route("/cel", false));
		assert!(!none.permits_route("/api/config/resources", true));
	}
}
