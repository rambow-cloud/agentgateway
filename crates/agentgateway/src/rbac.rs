//! Standalone management roles and the separate projection of model grants.
use crate::config_store::{ConfigResource, ConfigResourceKind};
use crate::http::apikey::{AllowedModels, TenantScope};
use anyhow::ensure;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::collections::{HashMap, HashSet};

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct ManagementRbac {
	/// Expected iss of verified JWT or OIDC credentials on the UI listener.
	pub issuer: String,
	/// Platform administrators identified by immutable subject (sub). Keep the admin port private.
	#[serde(default)]
	pub admins: Vec<String>,
	/// Additional management grants for verified subjects and IdP groups.
	#[serde(default)]
	pub policies: Vec<ManagementPolicy>,
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct ManagementPolicy {
	pub name: String,
	pub subjects: Vec<Subject>,
	pub grants: Vec<Grant>,
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub enum Subject {
	User(String),
	Group(String),
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Grant {
	pub resource: Resource,
	pub access: Access,
	/// Required for personal logs and budgets. Only owner: self is supported.
	#[serde(default, skip_serializing_if = "Option::is_none")]
	pub scope: Option<GrantScope>,
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(deny_unknown_fields)]
pub struct GrantScope {
	pub owner: Owner,
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
pub enum Owner {
	#[serde(rename = "self")]
	CurrentUser,
}

#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(rename_all = "camelCase")]
pub enum Resource {
	Audit,
	Logs,
	#[serde(rename = "llm.budget")]
	LlmBudget,
}

#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(rename_all = "camelCase")]
pub enum Access {
	View,
	Export,
	Delete,
}

impl ManagementPolicy {
	pub(crate) fn matches(&self, user: &str, groups: Option<&Value>) -> bool {
		self.subjects.iter().any(|subject| match subject {
			Subject::User(id) => id == user,
			Subject::Group(id) => match groups {
				Some(Value::String(g)) => g == id,
				Some(Value::Array(gs)) => {
					gs.iter().all(|g| g.as_str().is_some_and(valid))
						&& gs.iter().any(|g| g.as_str() == Some(id.as_str()))
				},
				_ => false,
			},
		})
	}
}

pub(crate) fn valid(text: &str) -> bool {
	!text.is_empty()
		&& text.len() <= 256
		&& text.trim() == text
		&& !text.chars().any(char::is_control)
}

impl ManagementRbac {
	pub(crate) fn validate(&self) -> anyhow::Result<()> {
		ensure!(
			valid(&self.issuer) && self.admins.iter().all(|s| valid(s)),
			"invalid config.rbac issuer or subject"
		);
		let mut names = HashSet::new();
		for policy in &self.policies {
			for grant in &policy.grants {
				ensure!(
					match grant.resource {
						Resource::Audit => grant.scope.is_none(),
						Resource::Logs | Resource::LlmBudget =>
							grant.scope.is_some() && grant.access == Access::View,
					},
					"invalid grant in {}: logs and llm.budget require view with owner: self, audit requires global scope",
					policy.name
				);
			}
			ensure!(
				valid(&policy.name)
					&& names.insert(&policy.name)
					&& !policy.grants.is_empty()
					&& !policy.subjects.is_empty()
					&& policy.subjects.iter().all(|s| match s {
						Subject::User(id) | Subject::Group(id) => valid(id),
					}),
				"invalid or duplicate config.rbac policy"
			);
		}
		Ok(())
	}
}

#[derive(Clone, Default, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct Directory {
	pub issuer: String,
	pub organizations: Vec<Organization>,
	#[serde(default, skip_serializing_if = "Vec::is_empty")]
	pub archived: Vec<ArchivedScope>,
	pub workspaces: Vec<Workspace>,
	pub users: Vec<User>,
	// Separate from editable profile data: renaming a person cannot re-enable access.
	#[serde(default, skip_serializing_if = "std::collections::BTreeSet::is_empty")]
	pub suspended: std::collections::BTreeSet<String>,
	// Keep revocation even if the user is subsequently deleted and recreated.
	#[serde(default, skip_serializing_if = "std::collections::BTreeMap::is_empty")]
	pub revoked_through: std::collections::BTreeMap<String, i64>,
	pub bindings: Vec<Binding>,
	#[serde(default, skip_serializing_if = "Vec::is_empty")]
	pub groups: Vec<Group>,
	#[serde(default, skip_serializing_if = "Vec::is_empty")]
	pub provisioned: Vec<Provisioned>,
	#[serde(default, skip_serializing_if = "Vec::is_empty")]
	pub sync: Vec<SyncBatch>,
	#[serde(default, skip_serializing_if = "Vec::is_empty")]
	pub pending: Vec<AccessRequest>,
	#[serde(default, skip_serializing_if = "Vec::is_empty")]
	pub reviews: Vec<AccessReview>,
	#[serde(default, skip_serializing_if = "Vec::is_empty")]
	pub exclusions: Vec<TenantScope>,
	#[serde(default, skip_serializing_if = "Vec::is_empty")]
	pub exits: Vec<Exit>,
	// Derived grants must never be saved as direct memberships.
	#[serde(skip)]
	pub resolved: Option<Vec<Binding>>,
	#[serde(skip)]
	pub inherited: HashSet<TenantScope>,
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct SyncUser {
	pub user_name: String,
	pub display_name: String,
	pub active: bool,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct SyncBatch {
	pub organization: String,
	pub batch: u64,
	pub full: bool,
	pub total: usize,
	pub users: Vec<SyncUser>,
	pub last: Option<SyncResult>,
	pub stale: bool,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct SyncResult {
	pub batch: u64,
	pub changed: usize,
	pub completed_at: i64,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct Provisioned {
	pub organization: String,
	pub id: String,
	pub external_id: Option<String>,
	#[serde(default, skip_serializing_if = "Vec::is_empty")]
	pub emails: Vec<ScimEmail>,
	// A group uses its server-assigned ID directly. Users have a separate OIDC subject.
	pub subject: Option<String>,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub(crate) struct ScimEmail {
	pub value: String,
	#[serde(rename = "type", skip_serializing_if = "Option::is_none")]
	pub kind: Option<String>,
	#[serde(skip_serializing_if = "Option::is_none")]
	pub primary: Option<bool>,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct ArchivedScope {
	pub organization: String,
	pub workspace: Option<String>,
	pub name: String,
	pub archived_at: i64,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct Organization {
	pub id: String,
	pub name: String,
	pub allowed_models: Vec<String>,
	pub admins: Vec<String>,
	#[serde(default, skip_serializing_if = "Option::is_none")]
	pub provisioner: Option<String>,
	pub members: Vec<String>,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct Workspace {
	pub organization: String,
	pub id: String,
	pub name: String,
	pub allowed_models: Vec<String>,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub(crate) struct User {
	pub id: String,
	pub name: String,
}

#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq)]
#[serde(rename_all = "camelCase")]
pub(crate) enum Role {
	WorkspaceAdmin,
	Developer,
	Viewer,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct AccessRequest {
	pub id: String,
	pub invitation: bool,
	pub creator: Option<String>,
	pub binding: Binding,
	pub hours: Option<u32>,
	pub deadline: i64,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct AccessReview {
	pub binding: Binding,
	pub reviewer: Option<String>,
	pub reviewed_at: i64,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub(crate) struct Exit {
	pub user: String,
	pub idp: bool,
	pub kubernetes: bool,
	pub policies: bool,
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct Binding {
	#[serde(default, skip_serializing_if = "Option::is_none")]
	pub expires_at: Option<i64>,
	pub scope: TenantScope,
	pub role: Role,
	pub allowed_models: Vec<String>,
}

#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq)]
#[serde(rename_all = "camelCase")]
pub(crate) enum GroupKind {
	Department,
	Group,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct Group {
	pub organization: String,
	pub id: String,
	pub name: String,
	pub kind: GroupKind,
	pub parent: Option<String>,
	pub members: Vec<String>,
	pub grants: Vec<GroupGrant>,
}

#[derive(Clone, Debug, PartialEq, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct GroupGrant {
	pub workspace: String,
	pub role: Role,
	pub allowed_models: Vec<String>,
}

impl Role {
	fn rank(self) -> u8 {
		match self {
			Self::WorkspaceAdmin => 2,
			Self::Developer => 1,
			Self::Viewer => 0,
		}
	}
}

fn exact_models(models: &[String]) -> anyhow::Result<()> {
	ensure!(
		models.iter().all(|m| valid(m) && !m.contains('*')),
		"Members require exact model names"
	);
	Ok(())
}

impl Directory {
	pub fn read(rows: &[ConfigResource]) -> anyhow::Result<Self> {
		match rows
			.iter()
			.find(|r| r.kind == ConfigResourceKind::AccessDirectory)
		{
			Some(row) => {
				let mut dir: Self = serde_json::from_value(row.value.clone())?;
				dir.validate()?;
				Ok(dir)
			},
			None => Ok(Self::default()),
		}
	}

	pub fn validate(&mut self) -> anyhow::Result<()> {
		self.resolve()?;
		if !self.reviews.is_empty() {
			let current: HashMap<_, _> = self
				.resolved
				.as_ref()
				.unwrap_or(&self.bindings)
				.iter()
				.map(|b| (&b.scope, b))
				.collect();
			self.reviews.retain(|r| {
				current
					.get(&r.binding.scope)
					.is_some_and(|b| *b == &r.binding)
			});
		}
		Ok(())
	}

	fn resolve(&mut self) -> anyhow::Result<()> {
		let mut users = HashSet::new();
		for user in &self.users {
			ensure!(
				valid(&user.id) && valid(&user.name) && users.insert(&user.id),
				"Invalid or duplicate user"
			);
		}
		ensure!(
			self.suspended.iter().all(|id| users.contains(id)),
			"Resume a suspended account before deleting its profile"
		);
		let mut orgs = HashSet::new();
		let mut eligible = HashSet::new();
		for org in &self.organizations {
			ensure!(
				valid(&org.id) && valid(&org.name) && orgs.insert(&org.id),
				"Invalid or duplicate organization"
			);
			if let Some(id) = &org.provisioner {
				ensure!(
					valid(id) && !users.contains(id),
					"SCIM requires a dedicated service subject"
				);
			}
			for id in org.members.iter().chain(&org.admins) {
				ensure!(
					users.contains(id),
					"Remove organization assignments before deleting a user"
				);
				eligible.insert((&org.id, id));
			}
			AllowedModels::compile(Some(org.allowed_models.clone()))?;
		}
		let mut spaces = HashSet::new();
		for w in &self.workspaces {
			ensure!(
				orgs.contains(&w.organization),
				"Workspace requires an existing organization"
			);
			ensure!(
				valid(&w.id) && valid(&w.name) && spaces.insert((&w.organization, &w.id)),
				"Invalid or duplicate workspace"
			);
			AllowedModels::compile(Some(w.allowed_models.clone()))?;
		}
		let mut bindings = HashSet::new();
		for b in &self.bindings {
			let s = &b.scope;
			ensure!(
				spaces.contains(&(&s.organization, &s.workspace)) && bindings.insert(s),
				"Missing workspace or duplicate membership"
			);
			ensure!(
				eligible.contains(&(&s.organization, &s.user)),
				"Assign the user to the organization first, or remove their workspace memberships before removing them"
			);
			exact_models(&b.allowed_models)?;
		}
		for record in &self.provisioned {
			ensure!(
				orgs.contains(&record.organization)
					&& match &record.subject {
						Some(user) => users.contains(user),
						None => self
							.groups
							.iter()
							.any(|g| g.organization == record.organization && g.id == record.id),
					},
				"Remove the SCIM assignment first"
			);
		}
		// A new grant supersedes any pending request, including a grant from SCIM.
		self
			.pending
			.retain(|r| !bindings.contains(&r.binding.scope));
		self.inherited.clear();
		if self.groups.is_empty() {
			self.exclusions.clear();
			self.resolved = None;
			return Ok(());
		}
		let mut groups = HashMap::new();
		for g in &self.groups {
			ensure!(
				orgs.contains(&g.organization)
					&& valid(&g.id)
					&& valid(&g.name)
					&& groups.insert((&g.organization, &g.id), g).is_none(),
				"Missing organization or invalid or duplicate group"
			);
			let mut seen = HashSet::new();
			for user in &g.members {
				ensure!(
					eligible.contains(&(&g.organization, user)) && seen.insert(user),
					"Invalid or duplicate group member"
				);
			}
			seen.clear();
			for grant in &g.grants {
				ensure!(
					spaces.contains(&(&g.organization, &grant.workspace)) && seen.insert(&grant.workspace),
					"Missing or duplicate group workspace"
				);
				exact_models(&grant.allowed_models)?;
			}
		}
		let mut effective: indexmap::IndexMap<_, _> = self
			.bindings
			.iter()
			.map(|b| (b.scope.clone(), b.clone()))
			.collect();
		let mut remaining = 100_000usize;
		for g in &self.groups {
			let mut node = g;
			let mut path = HashSet::new();
			loop {
				ensure!(
					path.insert(&node.id) && path.len() <= 32,
					"Department cycle or depth exceeds 32"
				);
				for grant in &node.grants {
					// Bound fan-out even when many overlapping groups grant the same scope.
					remaining = remaining
						.checked_sub(
							g.members
								.len()
								.max(1)
								.saturating_mul(1 + grant.allowed_models.len()),
						)
						.ok_or_else(|| anyhow::anyhow!("Too many inherited grants"))?;
					for user in &g.members {
						let scope = TenantScope {
							organization: g.organization.clone(),
							workspace: grant.workspace.clone(),
							user: user.clone(),
						};
						self.inherited.insert(scope.clone());
						let b = effective.entry(scope.clone()).or_insert_with(|| Binding {
							expires_at: None,
							scope,
							role: grant.role,
							allowed_models: Vec::new(),
						});
						ensure!(
							b.expires_at.is_none(),
							"Remove the temporary membership before adding a group grant"
						);
						if grant.role.rank() > b.role.rank() {
							b.role = grant.role;
						}
						b.allowed_models.extend_from_slice(&grant.allowed_models);
					}
				}
				let Some(parent) = &node.parent else { break };
				node = groups
					.get(&(&g.organization, parent))
					.filter(|p| p.kind == GroupKind::Department)
					.ok_or_else(|| anyhow::anyhow!("Parent must be a department in the same organization"))?;
			}
		}
		for b in effective.values_mut() {
			b.allowed_models.sort();
			b.allowed_models.dedup();
		}
		self
			.pending
			.retain(|r| !self.inherited.contains(&r.binding.scope));
		// A rejected inherited grant stays denied while any source still assigns it.
		self.exclusions.retain(|s| self.inherited.contains(s));
		for scope in &self.exclusions {
			ensure!(
				!bindings.contains(scope),
				"Clear the review exclusion before granting direct access"
			);
			effective.swap_remove(scope);
		}
		self.resolved = Some(effective.into_values().collect());
		Ok(())
	}

	pub fn effective(&self) -> &[Binding] {
		self.resolved.as_deref().unwrap_or(&self.bindings)
	}

	// Runtime permissions are always explicit. An administrative role grants no models.
	pub fn tenancy(&self) -> Value {
		// Group once, preserving directory order within every parent. Workspace
		// IDs are only unique inside their organization.
		let mut members: HashMap<_, Vec<Value>> = HashMap::new();
		for binding in self.effective() {
			let scope = &binding.scope;
			let allowed: &[String] = if self.suspended.contains(&scope.user) {
				&[]
			} else {
				&binding.allowed_models
			};
			let mut user = json!({"id":scope.user,"allowedModels":allowed});
			if let Some(deadline) = binding.expires_at {
				user["expiresAt"] = json!(deadline);
			}
			members
				.entry((&scope.organization, &scope.workspace))
				.or_default()
				.push(user);
		}
		let mut workspaces: HashMap<_, Vec<Value>> = HashMap::new();
		for w in &self.workspaces {
			let users = members
				.remove(&(&w.organization, &w.id))
				.unwrap_or_default();
			workspaces
				.entry(&w.organization)
				.or_default()
				.push(json!({"id":w.id, "allowedModels":w.allowed_models, "users":users}));
		}
		let orgs: Vec<_> = self
			.organizations
			.iter()
			.map(|o| {
				let spaces = workspaces.remove(&o.id).unwrap_or_default();
				json!({"id":o.id, "allowedModels":o.allowed_models, "workspaces":spaces})
			})
			.collect();
		json!({"organizations":orgs})
	}
}

/// Preflight can check file-owned policies without connecting to the database.
/// A policy supplied exclusively by the database is checked after overlay.
pub(crate) fn validate_llm(llm: &Value, materialized: bool) -> anyhow::Result<()> {
	ensure!(
		llm.pointer("/policies/tenancy").is_none(),
		"config.rbac manages tenancy; remove llm.policies.tenancy"
	);
	if materialized || llm.pointer("/policies/apiKey").is_some() {
		ensure!(
			llm.pointer("/policies/apiKey/mode").and_then(Value::as_str) == Some("strict"),
			"config.rbac requires strict LLM API key authentication"
		);
	}
	Ok(())
}

/// Apply the directory to the same generation as the keys. An empty directory
/// must still exclude global keys from the managed LLM router.
pub(crate) fn project(config: &mut Value, rows: &[ConfigResource]) -> anyhow::Result<()> {
	let directory = Directory::read(rows)?;
	let Some(issuer) = config
		.pointer("/config/rbac/issuer")
		.and_then(Value::as_str)
	else {
		ensure!(
			directory.issuer.is_empty(),
			"This database requires config.rbac"
		);
		return Ok(());
	};
	ensure!(
		directory.issuer.is_empty() || directory.issuer == issuer,
		"RBAC directory belongs to another issuer"
	);
	if let Some(llm) = config.get_mut("llm") {
		validate_llm(llm, true)?;
		llm["policies"]["tenancy"] = directory.tenancy();
	}
	Ok(())
}

#[cfg(test)]
mod tests {
	use super::*;

	#[test]
	fn projection_preserves_order_and_scopes_repeated_workspace_names() {
		let mut dir: Directory = serde_json::from_value(json!({
            "issuer": "issuer",
            "users": [{"id":"alice","name":"Alice"},{"id":"bob","name":"Bob"}],
            "organizations": [
                {"id":"b","name":"B","allowedModels":[],"admins":["bob"],"members":[]},
                {"id":"a","name":"A","allowedModels":[],"admins":[],"members":["alice","bob"]},
                {"id":"empty","name":"Empty","allowedModels":[],"admins":[],"members":[]}
            ],
            "workspaces": [
                {"organization":"a","id":"same","name":"First","allowedModels":[]},
                {"organization":"b","id":"same","name":"Second","allowedModels":[]},
                {"organization":"a","id":"empty","name":"Empty","allowedModels":[]}
            ],
            "bindings": [
                {"scope":{"organization":"a","workspace":"same","user":"bob"},"role":"developer","allowedModels":["fast"]},
                {"scope":{"organization":"b","workspace":"same","user":"bob"},"role":"developer","allowedModels":["large"]},
                {"scope":{"organization":"a","workspace":"same","user":"alice"},"role":"viewer","allowedModels":[]}
            ]
        })).unwrap();
		dir.validate().unwrap();
		let projection = dir.tenancy();
		let orgs = &projection["organizations"];
		assert_eq!(orgs[0]["id"], "b");
		assert_eq!(
			orgs[0]["workspaces"][0]["users"],
			json!([{"id":"bob","allowedModels":["large"]}])
		);
		assert_eq!(
			orgs[1]["workspaces"][0]["users"],
			json!([{"id":"bob","allowedModels":["fast"]},{"id":"alice","allowedModels":[]}])
		);
		assert_eq!(orgs[1]["workspaces"][1]["users"], json!([]));
		assert_eq!(orgs[2]["workspaces"], json!([]));
		dir.bindings[1].scope.user = "alice".into();
		assert!(dir.validate().is_err());
	}
}
