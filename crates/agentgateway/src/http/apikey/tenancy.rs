//! Resolve memberships once at configuration load. The request path only needs
//! the authenticated key's existing model filter and server-issued CEL claims.
use super::*;

#[apply(schema!)]
#[derive(PartialEq, Eq, Hash)]
pub struct TenantScope {
	pub organization: String,
	pub workspace: String,
	pub user: String,
}

#[apply(schema_de!)]
pub(crate) struct LLMTenancy {
	/// Organizations with independent workspace and user memberships.
	organizations: Vec<TenantOrganization>,
}

#[apply(schema_de!)]
struct TenantOrganization {
	id: String,
	/// Maximum model access across this organization. Supports allowedModels patterns.
	allowed_models: Vec<String>,
	workspaces: Vec<TenantWorkspace>,
}

#[apply(schema_de!)]
struct TenantWorkspace {
	id: String,
	/// Model patterns within the organization's allowance.
	allowed_models: Vec<String>,
	users: Vec<TenantUser>,
}

#[apply(schema_de!)]
struct TenantUser {
	id: String,
	/// Exclusive membership deadline in Unix seconds. Checked on each request.
	expires_at: Option<i64>,
	/// Explicit public model names. Wildcards are not accepted. An empty list revokes model access.
	allowed_models: Vec<String>,
}

#[derive(Debug, Clone)]
pub(super) struct Memberships(HashMap<TenantScope, (Vec<String>, Option<i64>)>);

fn check_id<'a>(kind: &str, id: &'a str, seen: &mut HashSet<&'a str>) -> anyhow::Result<()> {
	anyhow::ensure!(
		!id.is_empty() && id.trim() == id && !id.chars().any(char::is_control),
		"invalid {kind} id in llm.policies.tenancy"
	);
	anyhow::ensure!(
		seen.insert(id),
		"duplicate {kind} id {id:?} in llm.policies.tenancy"
	);
	Ok(())
}

impl LocalAPIKeys {
	/// File-only validation has no database snapshot. Validate the same
	/// scoped-key shape and metadata, granting no models until projection
	/// resolves the subjects against the real directory.
	pub(crate) fn preflight_scopes(&mut self) -> anyhow::Result<()> {
		anyhow::ensure!(
			self.mode == Mode::Strict,
			"config.rbac requires strict LLM API key authentication"
		);
		let mut pending = HashMap::new();
		for key in &self.keys {
			let scope = match key {
				LocalAPIKey::Key { scope, .. } | LocalAPIKey::Sha256 { scope, .. } => scope.as_ref(),
			}
			.ok_or_else(|| anyhow::anyhow!("config.rbac requires a scope on every local API key"))?;
			anyhow::ensure!(
				[&scope.organization, &scope.workspace, &scope.user]
					.into_iter()
					.all(|id| crate::rbac::valid(id)),
				"invalid RBAC key scope"
			);
			pending.entry(scope.clone()).or_default();
		}
		self.memberships = Some(Memberships(pending));
		Ok(())
	}
}

impl LLMTenancy {
	pub(crate) fn attach(self, keys: &mut LocalAPIKeys) -> anyhow::Result<()> {
		anyhow::ensure!(
			keys.mode == Mode::Strict,
			"llm.policies.tenancy requires strict API key authentication"
		);
		let mut memberships = HashMap::new();
		let mut org_ids = HashSet::new();
		for org in &self.organizations {
			check_id("organization", &org.id, &mut org_ids)?;
			let org_models = AllowedModels::compile(Some(org.allowed_models.clone()))?;
			let mut workspace_ids = HashSet::new();
			for workspace in &org.workspaces {
				check_id("workspace", &workspace.id, &mut workspace_ids)?;
				let workspace_models = AllowedModels::compile(Some(workspace.allowed_models.clone()))?;
				let mut user_ids = HashSet::new();
				for user in &workspace.users {
					check_id("user", &user.id, &mut user_ids)?;
					// Concrete names keep discovery and invocation identical, even for
					// overlapping prefix and suffix grants at the parent levels.
					let mut models = Vec::new();
					for model in &user.allowed_models {
						anyhow::ensure!(
							!model.trim().is_empty() && !model.contains('*'),
							"tenant user allowedModels requires exact model names"
						);
						if org_models.allows(model) && workspace_models.allows(model) {
							models.push(model.clone());
						}
					}
					memberships.insert(
						TenantScope {
							organization: org.id.clone(),
							workspace: workspace.id.clone(),
							user: user.id.clone(),
						},
						(models, user.expires_at),
					);
				}
			}
		}
		keys.memberships = Some(Memberships(memberships));
		Ok(())
	}
}

impl Memberships {
	pub(super) fn bind(
		&self,
		scope: TenantScope,
		metadata: &mut UserMetadata,
		key_models: &AllowedModels,
	) -> anyhow::Result<(AllowedModels, Option<i64>)> {
		let (models, deadline) = self
			.0
			.get(&scope)
			.ok_or_else(|| anyhow::anyhow!("unknown API key tenant scope {scope:?}"))?;
		if metadata.is_null() {
			*metadata = serde_json::json!({});
		}
		let object = metadata
			.as_object_mut()
			.ok_or_else(|| anyhow::anyhow!("scoped API key metadata must be an object"))?;
		anyhow::ensure!(
			!object.contains_key("tenant"),
			"metadata.tenant is reserved for scoped API keys"
		);
		// Normalize legacy rows as well as file keys at the point of use.
		object.insert("agentgateway.dev/owner".into(), scope.user.clone().into());
		object.insert("tenant".into(), serde_json::to_value(scope)?);
		Ok((
			AllowedModels::compile(Some(
				models
					.iter()
					.filter(|model| key_models.allows(model))
					.cloned()
					.collect(),
			))?,
			*deadline,
		))
	}
}
