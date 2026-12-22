//! Dedicated scoped API. The generic config and telemetry APIs remain platform-only.
pub(super) mod scim;
mod sync;
use super::*;
use crate::config_store::{self, ConfigResourceKind as Kind};
use crate::http::apikey::TenantScope;
use crate::rbac::{
	AccessRequest, AccessReview, ArchivedScope, Binding, Directory, Exit, Group, ManagementRbac,
	Organization, Role, User, Workspace,
};
use serde::Deserialize;
use serde_json::json;
use std::collections::HashSet;

#[derive(Clone, Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct Principal {
	pub(super) subject: Option<String>,
	#[serde(skip)]
	issued_at: Option<i64>,
	pub(super) audit: bool,
	pub(super) audit_export: bool,
	pub(super) audit_delete: bool,
	own_logs: bool,
	own_budgets: bool,
	pub(super) platform_admin: bool,
}

pub(super) fn denied() -> ErrorResponse {
	ErrorResponse::Status(StatusCode::FORBIDDEN, "Access denied".into())
}

fn require(ok: bool) -> Result<(), ErrorResponse> {
	if ok { Ok(()) } else { Err(denied()) }
}

pub(super) fn authenticate(
	cfg: &ManagementRbac,
	req: &crate::http::Request,
) -> Result<Principal, ErrorResponse> {
	if req.extensions().get::<AdminListener>().is_some() {
		return Ok(Principal::admin_listener());
	}
	// Consume verified claims only. Neither request headers nor the editable
	// standardAttributes mapping can promote a caller to an administrator.
	let claims = req
		.extensions()
		.get::<crate::http::jwt::Claims>()
		.ok_or_else(denied)?;
	require(claims.inner.get("iss").and_then(Value::as_str) == Some(cfg.issuer.as_str()))?;
	let sub = claims
		.inner
		.get("sub")
		.and_then(Value::as_str)
		.filter(|s| !s.is_empty())
		.ok_or_else(denied)?;
	let platform_admin = cfg.admins.iter().any(|s| s == sub);
	let path = req.uri().path();
	let mut audit = platform_admin;
	let mut audit_export = platform_admin;
	let mut audit_delete = false;
	let (mut own_logs, mut own_budgets) = (false, false);
	for policy in cfg
		.policies
		.iter()
		.filter(|policy| policy.matches(sub, claims.inner.get("groups")))
	{
		for grant in &policy.grants {
			use crate::rbac::{Access, Resource};
			match (grant.resource, grant.access) {
				(Resource::Audit, Access::View) => audit = true,
				(Resource::Audit, Access::Export) => audit_export = true,
				(Resource::Audit, Access::Delete) => audit_delete = true,
				(Resource::Logs, Access::View) if grant.scope.is_some() => own_logs = true,
				(Resource::LlmBudget, Access::View) if grant.scope.is_some() => own_budgets = true,
				_ => return Err(denied()),
			}
		}
	}
	if !platform_admin {
		require(
			((own_logs || own_budgets) && path == "/api/config/access/activity")
				|| path.starts_with("/api/scim/")
				|| (audit && path == "/api/audit")
				|| ((audit || audit_delete) && path == "/api/audit/archive")
				|| (audit_export && path == "/api/audit/export")
				|| matches!(
					path,
					"/api/runtime"
						| "/api/config/access"
						| "/api/config/access/directory"
						| "/api/auth/login"
				),
		)?;
	}
	Ok(Principal {
		subject: Some(sub.into()),
		issued_at: match req
			.extensions()
			.get::<crate::http::oidc::AuthenticatedSession>()
		{
			Some(session) => session.login_iat,
			None => claims.inner.get("iat").and_then(Value::as_i64),
		},
		audit,
		audit_export,
		audit_delete,
		own_logs,
		own_budgets,
		platform_admin,
	})
}

impl Principal {
	fn admin_listener() -> Self {
		Principal {
			subject: None,
			issued_at: None,
			platform_admin: true,
			audit: true,
			audit_export: true,
			audit_delete: false,
			own_logs: false,
			own_budgets: false,
		}
	}

	pub(super) fn check_session(&self, dir: &Directory) -> Result<(), ErrorResponse> {
		let Some(id) = &self.subject else {
			return Ok(());
		};
		if dir.suspended.contains(id) {
			return Err(ErrorResponse::Status(
				StatusCode::FORBIDDEN,
				"Account suspended".into(),
			));
		}
		if let Some(cutoff) = dir.revoked_through.get(id)
			&& !self
				.issued_at
				.is_some_and(|iat| iat > *cutoff && iat <= Utc::now().timestamp())
		{
			return Err(ErrorResponse::Status(
				StatusCode::FORBIDDEN,
				"Session revoked. Sign in again with a newly issued token.".into(),
			));
		}
		Ok(())
	}

	fn can_read_activity(&self, dir: &Directory, scope: &TenantScope) -> bool {
		(self.own_logs || self.own_budgets)
			&& self.is(&scope.user)
			&& dir
				.effective()
				.iter()
				.any(|b| b.scope == *scope && b.expires_at.is_none_or(|end| end > Utc::now().timestamp()))
	}
	fn is(&self, id: &str) -> bool {
		self.subject.as_deref() == Some(id)
	}
	// Built from the same snapshot used to validate the change. Never cache
	// across requests: role revocation must affect the next request.
	fn permissions<'a>(&'a self, dir: &'a Directory) -> Permissions<'a> {
		let mut p = Permissions {
			who: self,
			organizations: HashSet::new(),
			workspaces: HashSet::new(),
			issuable: HashSet::new(),
		};
		for o in &dir.organizations {
			if self.platform_admin || o.admins.iter().any(|u| self.is(u)) {
				p.organizations.insert(o.id.as_str());
			}
		}
		let now = Utc::now().timestamp();
		for b in dir.effective() {
			if b.expires_at.is_some_and(|end| end <= now) {
				continue;
			}
			let s = &b.scope;
			if self.is(&s.user) && b.role == Role::WorkspaceAdmin {
				p.workspaces
					.insert((s.organization.as_str(), s.workspace.as_str()));
			}
			if !dir.suspended.contains(&s.user)
				&& (self.platform_admin || (self.is(&s.user) && b.role != Role::Viewer))
			{
				p.issuable.insert(s);
			}
		}
		p
	}

	fn view(
		&self,
		dir: &Directory,
		rows: &[ConfigResource],
		generation: i64,
		allow_issuance: bool,
		admins: &[String],
	) -> Value {
		let p = self.permissions(dir);
		let mut places = HashSet::new();
		let mut orgs = HashSet::new();
		let mut subjects = HashSet::new();
		let visible = |b: &Binding| {
			p.space_admin(&b.scope.organization, &b.scope.workspace)
				|| (self.is(&b.scope.user) && b.expires_at.is_none_or(|t| Utc::now().timestamp() < t))
		};
		let direct: Vec<_> = dir.bindings.iter().filter(|b| visible(b)).collect();
		let direct_scopes: HashSet<_> = direct.iter().map(|b| &b.scope).collect();
		let mut inherited = Vec::new();
		let mut editable = Vec::new();
		let mut issuable = Vec::new();
		let mut bindings = Vec::new();
		for b in dir.effective() {
			let s = &b.scope;
			if !visible(b) {
				continue;
			}
			places.insert((s.organization.as_str(), s.workspace.as_str()));
			subjects.insert(s.user.as_str());
			bindings.push(b);
			if dir.inherited.contains(s) {
				inherited.push(s);
			}
			if p.can_manage(b) && direct_scopes.contains(s) {
				editable.push(s);
			}
			if allow_issuance && p.can_issue(s) {
				issuable.push(s);
			}
		}
		let mut workspaces = Vec::new();
		let mut managed = Vec::new();
		for w in &dir.workspaces {
			if p.org_admin(&w.organization) || places.contains(&(w.organization.as_str(), w.id.as_str()))
			{
				orgs.insert(w.organization.as_str());
				workspaces.push(w);
				if p.space_admin(&w.organization, &w.id) {
					managed.push(json!({"organization":w.organization,"workspace":w.id}));
				}
			}
		}
		let mut organizations = Vec::new();
		let mut managed_orgs = Vec::new();
		for o in &dir.organizations {
			if p.org_admin(&o.id) {
				managed_orgs.push(&o.id);
				subjects.extend(o.members.iter().chain(&o.admins).map(String::as_str));
				let mut visible = o.clone();
				if !self.platform_admin {
					visible.provisioner = None;
				}
				organizations.push(visible);
			} else if orgs.contains(o.id.as_str()) {
				organizations.push(Organization {
					provisioner: None,
					id: o.id.clone(),
					name: o.name.clone(),
					allowed_models: o.allowed_models.clone(),
					admins: Vec::new(),
					members: Vec::new(),
				});
			}
		}
		subjects.extend(
			dir
				.provisioned
				.iter()
				.filter(|r| p.org_admin(&r.organization))
				.filter_map(|r| r.subject.as_deref()),
		);
		let users: Vec<_> = dir
			.users
			.iter()
			.filter(|u| self.platform_admin || self.is(&u.id) || subjects.contains(u.id.as_str()))
			.map(|u| json!({"id":u.id,"name":u.name,"suspended":dir.suspended.contains(&u.id),"protectedAdmin":self.platform_admin && admins.contains(&u.id)}))
			.collect();
		let keys: Vec<_> = rows
			.iter()
			.filter(|r| r.kind == Kind::LlmApiKey)
			.filter_map(|r| {
				let scope: TenantScope = serde_json::from_value(r.value.get("scope")?.clone()).ok()?;
				let revoke = p.can_revoke(&scope);
				let activity = self.can_read_activity(dir, &scope);
				if !revoke && !activity {
					return None;
				}
				// Generic key metadata may contain arbitrary JSON. The directory
				// exposes only a display name, never a nested metadata object.
				let name = r
					.value
					.pointer("/metadata/name")
					.and_then(Value::as_str)
					.filter(|name| !name.trim().is_empty())
					.unwrap_or(&r.id);
				Some(json!({"id":r.id,"scope":scope,"name":name,"activity":activity,"revoke":revoke}))
			})
			.collect();
		json!({
				"principal": self,
				"sync":sync::view(dir,self,admins),
				"archived": dir.archived.iter().filter(|a|self.platform_admin || (a.workspace.is_some() && p.org_admin(&a.organization))).collect::<Vec<_>>(),
								"reviews":dir.reviews.iter().filter(|r|p.org_admin(&r.binding.scope.organization)).collect::<Vec<_>>(),
								"exclusions":dir.exclusions.iter().filter(|s|p.org_admin(&s.organization)).collect::<Vec<_>>(),
								"exits":if self.platform_admin {dir.exits.as_slice()} else {&[]},
								"pending":dir.pending.iter().filter(|r| r.deadline>Utc::now().timestamp() &&
										(self.is(&r.binding.scope.user)||p.org_admin(&r.binding.scope.organization))).collect::<Vec<_>>(),
				"generation":generation, "organizations":organizations, "workspaces":workspaces,
				"users":users, "bindings":bindings, "keys":keys,
				"provisioned":dir.provisioned.iter().filter(|r|p.org_admin(&r.organization)).map(|r|json!({"organization":r.organization,"id":r.id,"subject":r.subject})).collect::<Vec<_>>(),
				"directBindings":direct,"inherited":inherited,
				"groups":dir.groups.iter().filter(|g|p.org_admin(&g.organization)).collect::<Vec<_>>(),
				"permissions":{
						"manageOrganizations":self.platform_admin,
						"manageWorkspaces":managed_orgs, "manageMembers":managed,
						"editBindings":editable, "issueKeys":issuable
				}
		})
	}
}

struct Permissions<'a> {
	who: &'a Principal,
	organizations: HashSet<&'a str>,
	workspaces: HashSet<(&'a str, &'a str)>,
	issuable: HashSet<&'a TenantScope>,
}

impl Permissions<'_> {
	fn org_admin(&self, org: &str) -> bool {
		self.organizations.contains(org)
	}
	fn space_admin(&self, org: &str, workspace: &str) -> bool {
		self.org_admin(org) || self.workspaces.contains(&(org, workspace))
	}
	fn can_manage(&self, b: &Binding) -> bool {
		let s = &b.scope;
		self.who.platform_admin
			|| (!self.who.is(&s.user)
				&& (self.org_admin(&s.organization)
					|| (b.role != Role::WorkspaceAdmin && self.space_admin(&s.organization, &s.workspace))))
	}
	fn can_issue(&self, s: &TenantScope) -> bool {
		self.issuable.contains(s)
	}
	fn can_revoke(&self, s: &TenantScope) -> bool {
		self.can_issue(s) || self.space_admin(&s.organization, &s.workspace)
	}
}

// An organization administrator may narrow workspace limits. Reopening
// previously withheld personal grants requires a different administrator.
fn check_workspace_change(
	dir: &Directory,
	who: &Principal,
	next: &Workspace,
) -> Result<(), ErrorResponse> {
	require(who.permissions(dir).org_admin(&next.organization))?;
	if who.platform_admin {
		return Ok(());
	}
	let Some(own) = dir.effective().iter().find(|b| {
		b.scope.organization == next.organization
			&& b.scope.workspace == next.id
			&& who.is(&b.scope.user)
	}) else {
		return Ok(());
	};
	let old = dir
		.workspaces
		.iter()
		.find(|w| w.organization == next.organization && w.id == next.id)
		.ok_or_else(denied)?;
	let compile = |models: &[String]| {
		crate::http::apikey::AllowedModels::compile(Some(models.to_vec()))
			.map_err(|e| ErrorResponse::Status(StatusCode::UNPROCESSABLE_ENTITY, e.to_string()))
	};
	let before = compile(&old.allowed_models)?;
	let after = compile(&next.allowed_models)?;
	if own
		.allowed_models
		.iter()
		.any(|m| after.allows(m) && !before.allows(m))
	{
		return Err(ErrorResponse::Status(
			StatusCode::FORBIDDEN,
			"Another administrator must approve changes that expand your own model access.".into(),
		));
	}
	Ok(())
}

fn issuance_enabled(app: &App) -> bool {
	!app.state.storage.is_read_only()
		&& app
			.state
			.config_reload_status
			.state
			.read()
			.unwrap()
			.config
			.as_ref()
			.is_some_and(|config| config.llm)
}

#[derive(Deserialize)]
#[serde(tag = "action", rename_all = "camelCase", deny_unknown_fields)]
pub(super) enum Change {
	StageSync {
		value: sync::Page,
	},
	ApplySync {
		organization: String,
		batch: u64,
	},
	ReviewAccess {
		scope: TenantScope,
		keep: bool,
	},
	RestoreInheritance {
		scope: TenantScope,
	},
	ConfirmExit {
		value: Exit,
	},
	ProposeAccess {
		invitation: bool,
		binding: Binding,
		hours: Option<u32>,
	},
	DecideAccess {
		id: String,
		accept: bool,
	},
	SaveGroup {
		value: Group,
	},
	RemoveGroup {
		organization: String,
		id: String,
	},
	SaveOrganization {
		value: Organization,
	},
	RemoveOrganization {
		id: String,
	},
	SaveWorkspace {
		value: Workspace,
	},
	RemoveWorkspace {
		organization: String,
		id: String,
	},
	SaveUser {
		value: User,
	},
	Onboard {
		users: Vec<User>,
		organization: String,
		workspace: String,
		role: Role,
		#[serde(rename = "allowedModels")]
		allowed_models: Vec<String>,
	},
	SuspendUser {
		id: String,
	},
	ResumeUser {
		id: String,
	},
	OffboardUser {
		id: String,
	},
	RemoveUser {
		id: String,
	},
	SaveBinding {
		value: Binding,
	},
	RemoveBinding {
		scope: TenantScope,
	},
	IssueKey {
		scope: TenantScope,
		name: String,
	},
	RevokeKey {
		id: String,
	},
}

impl Change {
	// Allow-list identifiers only. Names, credentials and model lists never enter the audit log.
	fn audit(&self) {
		use Change::*;
		match self {
			StageSync { value } => audit::target(
				"stageSync",
				"directorySync",
				&value.batch.to_string(),
				&value.organization,
				"",
			),
			ApplySync {
				organization,
				batch,
			} => audit::target(
				"applySync",
				"directorySync",
				&batch.to_string(),
				organization,
				"",
			),
			ReviewAccess { scope, keep } => audit::target(
				if *keep {
					"certifyAccess"
				} else {
					"revokeAccess"
				},
				"membership",
				&scope.user,
				&scope.organization,
				&scope.workspace,
			),
			RestoreInheritance { scope } => audit::target(
				"restoreInheritance",
				"membership",
				&scope.user,
				&scope.organization,
				&scope.workspace,
			),
			ConfirmExit { value } => audit::target("confirmExit", "user", &value.user, "", ""),
			ProposeAccess {
				invitation,
				binding,
				..
			} => audit::target(
				if *invitation {
					"invite"
				} else {
					"requestAccess"
				},
				"membership",
				&binding.scope.user,
				&binding.scope.organization,
				&binding.scope.workspace,
			),
			DecideAccess { id, accept } => audit::target(
				if *accept {
					"approveAccess"
				} else {
					"rejectAccess"
				},
				"request",
				id,
				"",
				"",
			),
			SaveGroup { value } => {
				audit::target("saveGroup", "group", &value.id, &value.organization, "")
			},
			RemoveGroup { organization, id } => {
				audit::target("removeGroup", "group", id, organization, "")
			},
			SaveOrganization { value } => {
				audit::target("saveOrganization", "organization", &value.id, &value.id, "")
			},
			RemoveOrganization { id } => audit::target("removeOrganization", "organization", id, id, ""),
			SaveWorkspace { value } => audit::target(
				"saveWorkspace",
				"workspace",
				&value.id,
				&value.organization,
				&value.id,
			),
			RemoveWorkspace { organization, id } => {
				audit::target("removeWorkspace", "workspace", id, organization, id)
			},
			Onboard {
				users,
				organization,
				workspace,
				role,
				..
			} => {
				audit::onboard(users, organization, workspace, *role);
			},
			SuspendUser { id } => audit::target("suspendUser", "user", id, "", ""),
			ResumeUser { id } => audit::target("resumeUser", "user", id, "", ""),
			OffboardUser { id } => audit::target("offboardUser", "user", id, "", ""),
			SaveUser { value } => audit::target("saveUser", "user", &value.id, "", ""),
			RemoveUser { id } => audit::target("removeUser", "user", id, "", ""),
			SaveBinding { value } => audit::target(
				"saveBinding",
				"membership",
				&value.scope.user,
				&value.scope.organization,
				&value.scope.workspace,
			),
			RemoveBinding { scope } => audit::target(
				"removeBinding",
				"membership",
				&scope.user,
				&scope.organization,
				&scope.workspace,
			),
			IssueKey { scope, .. } => audit::key("issueKey", scope),
			RevokeKey { .. } => audit::target("revokeKey", "llm.apiKey", "", "", ""),
		}
	}
}

fn replace<T>(items: &mut Vec<T>, value: T, matches: impl Fn(&T, &T) -> bool) {
	if let Some(item) = items.iter_mut().find(|old| matches(old, &value)) {
		*item = value;
	} else {
		items.push(value);
	}
}

fn conflict(message: &str) -> ErrorResponse {
	ErrorResponse::Status(StatusCode::UNPROCESSABLE_ENTITY, message.into())
}

fn edit(dir: &mut Directory, who: &Principal, change: Change) -> Result<(), ErrorResponse> {
	use Change::*;
	let offboard = matches!(change, OffboardUser { .. });
	let resume = matches!(change, ResumeUser { .. });
	match change {
		ReviewAccess { scope, keep } => {
			require(who.permissions(dir).org_admin(&scope.organization) && !who.is(&scope.user))?;
			let binding = dir
				.effective()
				.iter()
				.find(|b| b.scope == scope)
				.ok_or_else(denied)?;
			if keep {
				let now = Utc::now().timestamp();
				require(binding.expires_at.is_none_or(|end| now < end))?;
				let review = AccessReview {
					binding: binding.clone(),
					reviewer: who.subject.clone(),
					reviewed_at: now,
				};
				replace(&mut dir.reviews, review, |a, b| {
					a.binding.scope == b.binding.scope
				});
			} else {
				audit::summary(format!("Effective role {:?} → none", binding.role));
				dir.bindings.retain(|b| b.scope != scope);
				if dir.inherited.contains(&scope) {
					dir.exclusions.push(scope);
				}
			}
		},
		RestoreInheritance { scope } => {
			require(who.permissions(dir).org_admin(&scope.organization) && !who.is(&scope.user))?;
			dir.exclusions.retain(|s| s != &scope);
		},
		ConfirmExit { value } => {
			require(who.platform_admin && !who.is(&value.user))?;
			let index = dir
				.exits
				.iter()
				.position(|e| e.user == value.user)
				.ok_or_else(denied)?;
			audit::summary(format!(
				"IdP {}. Kubernetes {}. Traffic policies {}",
				value.idp, value.kubernetes, value.policies
			));
			if value.idp && value.kubernetes && value.policies {
				dir.exits.remove(index);
			} else {
				dir.exits[index] = value;
			}
		},
		ProposeAccess {
			invitation,
			binding,
			hours,
		} => {
			let scope = &binding.scope;
			let now = Utc::now().timestamp();
			require(
				crate::rbac::valid(&scope.user)
					&& binding.expires_at.is_none()
					&& hours.is_none_or(|h| (1..=2160).contains(&h)),
			)?;
			let org = dir
				.organizations
				.iter()
				.find(|o| o.id == scope.organization)
				.ok_or_else(denied)?;
			if invitation {
				require(
					who.permissions(dir).org_admin(&scope.organization)
						&& !who.is(&scope.user)
						&& (who.platform_admin
							|| org.members.contains(&scope.user)
							|| org.admins.contains(&scope.user)),
				)?;
			} else {
				require(
					who.is(&scope.user)
						&& (org.members.contains(&scope.user) || org.admins.contains(&scope.user)),
				)?;
			}
			dir.pending.retain(|r| r.deadline > now);
			require(
				!dir.pending.iter().any(|r| r.binding.scope == *scope)
					&& !dir.suspended.contains(&scope.user)
					&& !dir.exclusions.contains(scope)
					&& !dir.effective().iter().any(|b| b.scope == *scope)
					&& dir
						.workspaces
						.iter()
						.any(|w| w.organization == scope.organization && w.id == scope.workspace)
					&& binding
						.allowed_models
						.iter()
						.all(|m| crate::rbac::valid(m) && !m.contains('*')),
			)?;
			dir.pending.push(AccessRequest {
				id: uuid::Uuid::new_v4().to_string(),
				invitation,
				creator: who.subject.clone(),
				binding,
				hours,
				deadline: now + 7 * 86400,
			});
		},
		DecideAccess { id, accept } => {
			let index = dir
				.pending
				.iter()
				.position(|r| r.id == id)
				.ok_or_else(denied)?;
			let mut r = dir.pending.remove(index);
			let s = &r.binding.scope;
			let member = who.is(&s.user);
			let admin = who.permissions(dir).org_admin(&s.organization);
			require(member || admin)?;
			audit::target(
				if accept {
					"approveAccess"
				} else {
					"rejectAccess"
				},
				"membership",
				&s.user,
				&s.organization,
				&s.workspace,
			);
			if accept {
				let now = Utc::now().timestamp();
				require(
					r.deadline > now
						&& !dir.suspended.contains(&s.user)
						&& !dir.effective().iter().any(|b| b.scope == *s)
						&& if r.invitation {
							member
						} else {
							admin && !member
						},
				)?;
				let org = dir
					.organizations
					.iter_mut()
					.find(|o| o.id == s.organization)
					.ok_or_else(denied)?;
				if !org.members.contains(&s.user) && !org.admins.contains(&s.user) {
					require(
						r.invitation
							&& !dir
								.provisioned
								.iter()
								.any(|p| p.organization == org.id && p.subject.as_ref() == Some(&s.user)),
					)?;
					org.members.push(s.user.clone());
					if !dir.users.iter().any(|u| u.id == s.user) {
						dir.users.push(User {
							id: s.user.clone(),
							name: s.user.clone(),
						});
					}
				}
				r.binding.expires_at = r.hours.map(|h| now + i64::from(h) * 3600);
				dir.bindings.push(r.binding);
			}
		},
		SaveGroup { value } => {
			require(who.permissions(dir).org_admin(&value.organization))?;
			if dir
				.provisioned
				.iter()
				.any(|r| r.subject.is_none() && r.organization == value.organization && r.id == value.id)
			{
				require(dir.groups.iter().any(|g| {
					g.organization == value.organization
						&& g.id == value.id
						&& g.members == value.members
						&& g.name == value.name
						&& g.kind == value.kind
				}))?;
			}
			if !who.platform_admin {
				// Protect each grant source even when an equal direct role masks a change.
				let groups: std::collections::HashMap<_, _> = dir
					.groups
					.iter()
					.filter(|g| g.organization == value.organization)
					.map(|g| (&g.id, g))
					.collect();
				let includes_self = |g: &Group| g.members.iter().any(|u| who.is(u));
				require(!includes_self(&value) || groups.get(&value.id).is_some_and(|g| includes_self(g)))?;
				for group in groups.values().filter(|g| includes_self(g)) {
					let mut node = *group;
					loop {
						if node.id == value.id {
							require(node.parent == value.parent && node.grants == value.grants)?;
							break;
						}
						let Some(parent) = &node.parent else { break };
						node = groups[parent];
					}
				}
			}
			replace(&mut dir.groups, value, |a, b| {
				a.id == b.id && a.organization == b.organization
			});
		},
		RemoveGroup { organization, id } => {
			require(who.permissions(dir).org_admin(&organization))?;
			dir
				.groups
				.retain(|g| g.organization != organization || g.id != id);
		},
		SaveOrganization { value } => {
			require(who.platform_admin)?;
			if dir
				.archived
				.iter()
				.any(|a| a.workspace.is_none() && a.organization == value.id)
			{
				return Err(conflict("Archived organization IDs cannot be reused."));
			}
			if dir
				.organizations
				.iter()
				.any(|o| o.id != value.id && o.name == value.name)
			{
				return Err(conflict("Organization name already in use."));
			}
			let existing = dir.organizations.iter().find(|o| o.id == value.id);
			if let Some(old) = existing {
				if old.provisioner != value.provisioner {
					dir.sync.retain(|b| b.organization != value.id);
				}
				if !old.admins.is_empty()
					&& old.admins != value.admins
					&& !value.admins.iter().any(|id| !dir.suspended.contains(id))
				{
					return Err(conflict(
						"Assign another active organization administrator first.",
					));
				}
				if old.allowed_models != value.allowed_models {
					dir
						.reviews
						.retain(|r| r.binding.scope.organization != value.id);
				}
				let member =
					|o: &Organization, id: &String| o.members.contains(id) || o.admins.contains(id);
				dir.pending.retain(|r| {
					let s = &r.binding.scope;
					s.organization != old.id
						|| ((!member(old, &s.user) || member(&value, &s.user))
							&& !r
								.creator
								.as_ref()
								.is_some_and(|id| old.admins.contains(id) && !value.admins.contains(id)))
				});
			}
			audit::organization_members(existing, &value);
			replace(&mut dir.organizations, value, |a, b| a.id == b.id);
		},
		RemoveOrganization { id } => {
			require(who.platform_admin)?;
			let pos = dir
				.organizations
				.iter()
				.position(|o| o.id == id)
				.ok_or_else(denied)?;
			let org = &dir.organizations[pos];
			let now = Utc::now().timestamp();
			if !org.members.is_empty()
				|| org.provisioner.is_some()
				|| dir.workspaces.iter().any(|w| w.organization == id)
				|| dir.groups.iter().any(|g| g.organization == id)
				|| dir
					.pending
					.iter()
					.any(|r| r.binding.scope.organization == id && r.deadline > now)
			{
				return Err(conflict(
					"Remove workspaces, groups, members, SCIM and active requests before archiving this organization.",
				));
			}
			dir.archived.push(ArchivedScope {
				organization: id.clone(),
				workspace: None,
				name: dir.organizations.remove(pos).name,
				archived_at: now,
			});
			dir.pending.retain(|r| r.binding.scope.organization != id);
		},
		Onboard {
			users,
			organization,
			workspace,
			role,
			allowed_models,
		} => {
			require(who.platform_admin)?;
			if !(1..=100).contains(&users.len()) {
				return Err(ErrorResponse::Status(
					StatusCode::UNPROCESSABLE_ENTITY,
					"Supply 1 to 100 people".into(),
				));
			}
			let mut assigned: HashSet<String> = dir
				.effective()
				.iter()
				.filter(|b| b.scope.organization == organization && b.scope.workspace == workspace)
				.map(|b| b.scope.user.clone())
				.collect();
			let org = dir
				.organizations
				.iter_mut()
				.find(|o| o.id == organization)
				.ok_or_else(denied)?;
			for user in users {
				let id = &user.id;
				let scope = TenantScope {
					user: id.clone(),
					organization: organization.clone(),
					workspace: workspace.clone(),
				};
				if dir.suspended.contains(id)
					|| !assigned.insert(id.clone())
					|| dir.users.iter().any(|u| u.id == *id && u.name != user.name)
				{
					return Err(ErrorResponse::Status(
						StatusCode::UNPROCESSABLE_ENTITY,
						"Suspended user, conflicting name or duplicate membership. No changes saved.".into(),
					));
				}
				if !org.members.contains(id) && !org.admins.contains(id) {
					org.members.push(id.clone());
				}
				if !dir.users.iter().any(|u| u.id == *id) {
					dir.users.push(user);
				}
				dir.bindings.push(Binding {
					expires_at: None,
					scope,
					role,
					allowed_models: allowed_models.clone(),
				});
			}
		},
		SuspendUser { id } | OffboardUser { id } | ResumeUser { id } => {
			require(who.platform_admin && !who.is(&id) && dir.users.iter().any(|u| u.id == id))?;
			if offboard
				&& dir.organizations.iter().any(|o| {
					o.admins.contains(&id)
						&& !o
							.admins
							.iter()
							.any(|a| a != &id && !dir.suspended.contains(a))
				}) {
				return Err(conflict(
					"Assign another active organization administrator before offboarding. Suspend the account to block access immediately.",
				));
			}
			if resume {
				require(!dir.exits.iter().any(|e| e.user == id))?;
				if dir.suspended.remove(&id) {
					dir.revoked_through.insert(id, Utc::now().timestamp());
				}
			} else {
				dir.suspended.insert(id.clone());
				dir
					.pending
					.retain(|r| r.binding.scope.user != id && r.creator.as_ref() != Some(&id));
				if offboard {
					if !dir.exits.iter().any(|e| e.user == id) {
						dir.exits.push(Exit {
							user: id.clone(),
							idp: false,
							kubernetes: false,
							policies: false,
						});
					}
					for org in &mut dir.organizations {
						org.admins.retain(|u| u != &id);
						org.members.retain(|u| u != &id);
					}
					for group in &mut dir.groups {
						group.members.retain(|u| u != &id);
					}
					dir.bindings.retain(|b| b.scope.user != id);
				}
			}
		},
		SaveUser { value } => {
			require(who.platform_admin)?;
			replace(&mut dir.users, value, |a, b| a.id == b.id);
		},
		RemoveUser { id } => {
			require(who.platform_admin)?;
			dir.users.retain(|u| u.id != id);
			dir
				.pending
				.retain(|r| r.binding.scope.user != id && r.creator.as_ref() != Some(&id));
		},
		SaveWorkspace { value } => {
			check_workspace_change(dir, who, &value)?;
			if dir
				.archived
				.iter()
				.any(|a| a.organization == value.organization && a.workspace.as_ref() == Some(&value.id))
			{
				return Err(conflict(
					"Archived workspace IDs cannot be reused in this organization.",
				));
			}
			if dir
				.workspaces
				.iter()
				.any(|w| w.organization == value.organization && w.id != value.id && w.name == value.name)
			{
				return Err(conflict(
					"Workspace name already in use in this organization.",
				));
			}
			if dir.workspaces.iter().any(|w| {
				w.organization == value.organization
					&& w.id == value.id
					&& w.allowed_models != value.allowed_models
			}) {
				dir.reviews.retain(|r| {
					r.binding.scope.organization != value.organization
						|| r.binding.scope.workspace != value.id
				});
			}
			replace(&mut dir.workspaces, value, |a, b| {
				a.id == b.id && a.organization == b.organization
			});
		},
		RemoveWorkspace { organization, id } => {
			require(who.permissions(dir).org_admin(&organization))?;
			let pos = dir
				.workspaces
				.iter()
				.position(|w| w.organization == organization && w.id == id)
				.ok_or_else(denied)?;
			let now = Utc::now().timestamp();
			let matches = |s: &TenantScope| s.organization == organization && s.workspace == id;
			if dir.bindings.iter().any(|b| matches(&b.scope))
				|| dir.groups.iter().any(|g| {
					g.organization == organization && g.grants.iter().any(|grant| grant.workspace == id)
				})
				|| dir
					.pending
					.iter()
					.any(|r| matches(&r.binding.scope) && r.deadline > now)
			{
				return Err(conflict(
					"Remove memberships, group grants and active requests before archiving this workspace.",
				));
			}
			dir.pending.retain(|r| !matches(&r.binding.scope));
			dir.archived.push(ArchivedScope {
				organization,
				workspace: Some(id),
				name: dir.workspaces.remove(pos).name,
				archived_at: now,
			});
		},
		SaveBinding { value } => {
			require(value.expires_at.is_none() && who.permissions(dir).can_manage(&value))?;
			if let Some(old) = dir.effective().iter().find(|b| b.scope == value.scope) {
				require(old.expires_at.is_none() && who.permissions(dir).can_manage(old))?;
			}
			replace(&mut dir.bindings, value, |a, b| a.scope == b.scope);
		},
		RemoveBinding { scope } => {
			let direct = dir
				.bindings
				.iter()
				.find(|b| b.scope == scope)
				.ok_or_else(denied)?;
			let old = dir
				.effective()
				.iter()
				.find(|b| b.scope == scope)
				.ok_or_else(denied)?;
			require(who.permissions(dir).can_manage(old))?;
			audit::summary(format!("Direct role {:?} → none", direct.role));
			dir.bindings.retain(|b| b.scope != scope);
		},
		StageSync { .. } | ApplySync { .. } | IssueKey { .. } | RevokeKey { .. } => unreachable!(),
	}
	dir
		.validate()
		.map_err(|e| ErrorResponse::Status(StatusCode::UNPROCESSABLE_ENTITY, e.to_string()))?;
	Ok(())
}

async fn load(
	app: &App,
	write: bool,
) -> Result<(ConfigResourceStore, config_store::Snapshot, Directory), ErrorResponse> {
	let cfg = app.state.rbac.as_ref().ok_or_else(denied)?;
	let store = app.config_resource_store()?;
	let store = if app.state.fleet.is_some() {
		store.for_directory()
	} else {
		store
	};
	let snapshot = if write {
		// Candidate validation on writes needs the complete configuration.
		store.snapshot(None).await
	} else {
		store.snapshot_with_directory(Kind::LlmApiKey).await
	}
	.map_err(resource_api_error)?;
	let mut dir = Directory::read(&snapshot.resources)?;
	if dir.issuer.is_empty() {
		dir.issuer.clone_from(&cfg.issuer);
	}
	require(dir.issuer == cfg.issuer)?;
	Ok((store, snapshot, dir))
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(super) struct ActivityQuery {
	key_id: String,
}

pub(super) async fn activity(
	State(app): State<App>,
	principal: Option<Extension<Principal>>,
	Query(query): Query<ActivityQuery>,
) -> Result<impl IntoResponse, ErrorResponse> {
	use crate::telemetry::log_store;
	let Extension(who) = principal.ok_or_else(denied)?;
	let (_, snap, dir) = load(&app, false).await?;
	let id = &query.key_id;
	let scope: TenantScope = snap
		.resources
		.iter()
		.find(|row| row.kind == Kind::LlmApiKey && &row.id == id)
		.and_then(|row| row.value.get("scope"))
		.and_then(|v| serde_json::from_value(v.clone()).ok())
		.ok_or_else(denied)?;
	require(who.can_read_activity(&dir, &scope))?;
	let mut result = json!({});
	if who.own_budgets {
		result["budgets"] = json!(app.state.budget_policy.status_for_key(id)?.budgets);
	}
	if who.own_logs {
		result["logs"] = Value::Null;
		if log_store::enabled() {
			let filter = crate::telemetry::log::activity_owner(id, &scope);
			let page = log_store::search(log_store::SearchRequest {
				limit: Some(50),
				cursor: None,
				time_range: None,
				include_attributes: false,
				filters: log_store::LogFilters {
					attributes: std::collections::BTreeMap::from([(
						crate::telemetry::log::ACTIVITY_OWNER.into(),
						json!(filter),
					)]),
					..Default::default()
				},
			})
			.await
			.map_err(|_| {
				ErrorResponse::Status(
					StatusCode::SERVICE_UNAVAILABLE,
					"Request logs unavailable".into(),
				)
			})?;
			// Whitelist summary fields. LogEntry itself includes prompt previews.
			result["logs"] = Value::Array(
				page
					.logs
					.into_iter()
					.map(|row| {
						json!({
								"id":row.id,"completedAt":row.completed_at,"model":row.gen_ai.request_model,
								"status":row.http_status,"usage":row.usage,"cost":row.cost
						})
					})
					.collect(),
			);
		}
	}
	Ok(([("cache-control", "no-store")], Json(result)))
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct DirectoryQuery {
	kind: String,
	#[serde(default)]
	organization: String,
	#[serde(default)]
	id: String,
	#[serde(default)]
	q: String,
	limit: Option<i32>,
	#[serde(default)]
	offset: i32,
}

pub(super) async fn directory(
	State(app): State<App>,
	principal: Option<Extension<Principal>>,
	Query(query): Query<DirectoryQuery>,
) -> Result<impl IntoResponse, ErrorResponse> {
	let disabled = || ErrorResponse::Status(StatusCode::NOT_FOUND, "Directory disabled".into());
	let cfg = app.state.rbac.as_ref().ok_or_else(disabled)?;
	let Extension(who) = principal.ok_or_else(denied)?;
	let subject = who.subject.ok_or_else(denied)?;
	let crate::database::DatabasePool::Postgres(pool) = app.config_resource_store()?.pool() else {
		return Err(disabled());
	};
	let limit = query.limit.unwrap_or(25);
	if !matches!(
		query.kind.as_str(),
		"members" | "organizations" | "workspaces"
	) || !(1..=100).contains(&limit)
		|| query.offset < 0
		|| [&query.organization, &query.q, &query.id]
			.iter()
			.any(|v| v.len() > 256 || v.contains('\0'))
	{
		return Err(ErrorResponse::Status(
			StatusCode::BAD_REQUEST,
			"Invalid directory filter".into(),
		));
	}
	let unavailable = || {
		ErrorResponse::Status(
			StatusCode::SERVICE_UNAVAILABLE,
			"Directory unavailable".into(),
		)
	};
	let fetch = sqlx::query_scalar::<_, Option<Value>>(
		"SELECT agw_directory_session_page(current_schema(),$1,$2,$3,$4,$5,$6,$7,$8,$9)",
	)
	.bind(&cfg.issuer)
	.bind(subject)
	.bind(query.kind)
	.bind(query.organization)
	.bind(query.id)
	.bind(query.q)
	.bind(limit)
	.bind(query.offset)
	.bind(who.issued_at)
	.fetch_one(&pool);
	let result = tokio::time::timeout(Duration::from_secs(10), fetch)
		.await
		.map_err(|_| unavailable())?
		.map_err(|e| {
			if e.as_database_error().and_then(|d| d.code()).as_deref() == Some("42883") {
				disabled()
			} else {
				unavailable()
			}
		})?
		.ok_or_else(denied)?;
	Ok(([("cache-control", "no-store")], Json(result)))
}

pub(super) async fn list(
	State(app): State<App>,
	principal: Option<Extension<Principal>>,
) -> Result<impl IntoResponse, ErrorResponse> {
	let Extension(who) = principal.ok_or_else(denied)?;
	let (_, snap, dir) = load(&app, false).await?;
	Ok((
		[("cache-control", "no-store")],
		Json(who.view(
			&dir,
			&snap.resources,
			snap.generation,
			issuance_enabled(&app),
			&app.state.rbac.as_ref().ok_or_else(denied)?.admins,
		)),
	))
}

pub(super) fn check_subject(who: &Principal, headers: &HeaderMap) -> Result<(), ErrorResponse> {
	// A second browser tab may have switched sessions since this form opened.
	// This optional client precondition can only reject a write. Authorization
	// always uses the verified principal above.
	if let Some(expected) = headers.get("x-agentgateway-expected-subject") {
		let decoded = percent_encoding::percent_decode(expected.as_bytes()).collect::<Vec<_>>();
		let subject: Option<String> = serde_json::from_slice(&decoded).map_err(|_| denied())?;
		if subject != who.subject {
			return Err(ErrorResponse::Status(
				StatusCode::PRECONDITION_FAILED,
				"The signed-in account changed. Refresh before saving.".into(),
			));
		}
	}
	Ok(())
}

pub(super) async fn update(
	State(app): State<App>,
	principal: Option<Extension<Principal>>,
	headers: HeaderMap,
	Json(change): Json<Change>,
) -> Result<impl IntoResponse, ErrorResponse> {
	let Extension(who) = principal.ok_or_else(denied)?;
	change.audit();
	check_subject(&who, &headers)?;
	app.ensure_writable()?;
	let (store, snap, mut dir) = load(&app, true).await?;
	audit::version(Some(snap.generation));
	if parse_if_match(&headers)? != Some(snap.generation) {
		return Err(ErrorResponse::Status(
			StatusCode::PRECONDITION_FAILED,
			"Access settings changed. Refresh before saving.".into(),
		));
	}
	who.check_session(&dir)?;
	let mut revoked = Vec::new();
	if let Change::SuspendUser { id } | Change::ResumeUser { id } | Change::OffboardUser { id } =
		&change
	{
		require(
			who.platform_admin
				&& !app
					.state
					.rbac
					.as_ref()
					.ok_or_else(denied)?
					.admins
					.contains(id),
		)?;
		if matches!(change, Change::OffboardUser { .. }) {
			revoked = snap
				.resources
				.iter()
				.filter(|r| {
					r.kind == Kind::LlmApiKey
						&& r.value.pointer("/scope/user").and_then(Value::as_str) == Some(id.as_str())
				})
				.map(|r| r.id.clone())
				.collect();
			audit::summary(format!(
				"Remove {} memberships and revoke {} keys",
				dir
					.effective()
					.iter()
					.filter(|b| b.scope.user == *id)
					.count(),
				revoked.len()
			));
		}
	}
	let mut secret = None;
	let mut delete = None;
	let mut writes = Vec::new();
	match change {
		Change::StageSync { value } => {
			sync::stage(&mut dir, &who, value)?;
			sync::check_capacity(
				&dir,
				&snap,
				&app.state.rbac.as_ref().ok_or_else(denied)?.admins,
			)?;
			writes.push(directory_write(&dir)?);
		},
		Change::ApplySync {
			organization,
			batch,
		} => {
			require(who.platform_admin)?;
			let admins = &app.state.rbac.as_ref().ok_or_else(denied)?.admins;
			require(
				!dir
					.organizations
					.iter()
					.any(|o| o.id == organization && o.provisioner.as_deref().is_some_and(|id| who.is(id))),
			)?;
			sync::apply(&mut dir, &organization, batch, admins)?;
			dir
				.validate()
				.map_err(|_| conflict("Resolve the conflicting assignments before retrying."))?;
			sync::check_capacity(&dir, &snap, admins)?;
			revoked = orphan_keys(&dir, &snap, &organization);
			audit::summary(format!("Revoked {} managed keys", revoked.len()));
			writes.push(directory_write(&dir)?);
		},
		Change::IssueKey { scope, name } => {
			require(issuance_enabled(&app) && who.permissions(&dir).can_issue(&scope))?;
			if name.trim().is_empty() || name.len() > 128 || name.chars().any(char::is_control) {
				return Err(ErrorResponse::Status(
					StatusCode::BAD_REQUEST,
					"Invalid key name".into(),
				));
			}
			let mut request = ConfigResourceUpsertRequest {
				resources: vec![config_store::ConfigResourceUpsert {
					value: json!({"scope":scope,"metadata":{"name":name}}),
				}],
			};
			secret = config_store::generate_api_keys(&mut request)?
				.pop()
				.flatten();
			writes =
				config_store::prepare_resources(Kind::LlmApiKey, request).map_err(resource_api_error)?;
			audit::key_id(&writes[0].id);
			AuthorizationContext::default().authorize_write(&mut writes[0], "", None)?;
		},
		Change::RevokeKey { id } => {
			let scope = snap
				.resources
				.iter()
				.find(|r| r.kind == Kind::LlmApiKey && r.id == id)
				.and_then(|row| row.value.get("scope"))
				.and_then(|v| serde_json::from_value(v.clone()).ok())
				.ok_or_else(denied)?;
			audit::key("revokeKey", &scope);
			audit::key_id(&id);
			require(who.permissions(&dir).can_revoke(&scope))?;
			delete = Some(id);
		},
		other => {
			if let Change::SaveBinding { value } = &other {
				let old = dir.bindings.iter().find(|b| b.scope == value.scope);
				let role = |b: &Binding| match b.role {
					Role::Developer => "developer",
					Role::WorkspaceAdmin => "workspaceAdmin",
					Role::Viewer => "viewer",
				};
				let changed = old.is_none_or(|b| b.allowed_models != value.allowed_models);
				audit::summary(format!(
					"Role {} → {}. Model grants {}",
					old.map(role).unwrap_or("none"),
					role(value),
					if changed { "changed" } else { "unchanged" }
				));
			}
			if let Change::DecideAccess { id, accept: true } = &other
				&& let Some(r) = dir.pending.iter().find(|r| r.id == *id && r.invitation)
				&& let Some(issuer) = &r.creator
			{
				require(
					!dir.suspended.contains(issuer)
						&& (app
							.state
							.rbac
							.as_ref()
							.is_some_and(|cfg| cfg.admins.contains(issuer))
							|| dir
								.organizations
								.iter()
								.any(|o| o.id == r.binding.scope.organization && o.admins.contains(issuer))),
				)?;
			}
			let affected_org = match &other {
				Change::ReviewAccess { scope, keep: false } => Some(scope.organization.clone()),
				Change::RemoveBinding { scope }
					if dir
						.bindings
						.iter()
						.any(|b| b.scope == *scope && b.expires_at.is_some()) =>
				{
					Some(scope.organization.clone())
				},
				Change::SaveGroup { value } => Some(value.organization.clone()),
				Change::RemoveGroup { organization, .. } => Some(organization.clone()),
				_ => None,
			};
			edit(&mut dir, &who, other)?;
			if let Some(org) = affected_org {
				revoked = orphan_keys(&dir, &snap, &org);
				audit::summary(format!(
					"Revoke {} keys with no remaining membership",
					revoked.len()
				));
			}
			writes.push(directory_write(&dir)?);
		},
	}
	let generation = commit(&app, &who, store, snap, writes, delete, revoked).await?;
	Ok((
		[("cache-control", "no-store")],
		Json(json!({"generation": generation,"key":secret})),
	))
}

fn orphan_keys(dir: &Directory, snap: &config_store::Snapshot, org: &str) -> Vec<String> {
	let retained: HashSet<_> = dir.effective().iter().map(|b| &b.scope).collect();
	snap
		.resources
		.iter()
		.filter(|r| r.kind == Kind::LlmApiKey)
		.filter_map(|row| {
			let scope: TenantScope = serde_json::from_value(row.value.get("scope")?.clone()).ok()?;
			(scope.organization == org && !retained.contains(&scope)).then(|| row.id.clone())
		})
		.collect()
}

fn directory_write(dir: &Directory) -> Result<PreparedResource, ErrorResponse> {
	Ok(PreparedResource {
		kind: Kind::AccessDirectory,
		id: "default".into(),
		value: serde_json::to_value(dir).map_err(anyhow::Error::from)?,
	})
}

async fn commit(
	app: &App,
	who: &Principal,
	store: ConfigResourceStore,
	snap: config_store::Snapshot,
	writes: Vec<PreparedResource>,
	delete: Option<String>,
	revoked: Vec<String>,
) -> Result<i64, ErrorResponse> {
	let expected = Some(snap.generation);
	let mut resources = snap.resources;
	if !revoked.is_empty() {
		resources.retain(|row| row.kind != Kind::LlmApiKey || !revoked.contains(&row.id));
	}
	let candidate = if let Some(id) = &delete {
		config_store::apply_delete(resources, Kind::LlmApiKey, id)
	} else {
		config_store::apply_prepared_upsert(resources, &writes).map_err(resource_api_error)?
	};
	// Never disclose unrelated provider configuration through validation diagnostics.
	if let Err(err) = validate_materialized_config(app, &candidate).await {
		if who.platform_admin {
			return Err(err);
		}
		return Err(ErrorResponse::Status(
			StatusCode::UNPROCESSABLE_ENTITY,
			"Configuration rejected. Revoke any dependent keys before removing membership.".into(),
		));
	}
	let pending = PendingWrite::begin(app).await;
	let generation = if let Some(id) = delete {
		let generation = store
			.delete(Kind::LlmApiKey, &id, expected)
			.await
			.map_err(resource_api_error)?;
		pending.committed();
		generation
	} else {
		let result = store
			.upsert_with_revocations(writes, expected, &revoked)
			.await
			.map_err(resource_api_error)?;
		if result.changed() {
			pending.committed();
		}
		result.generation.unwrap_or(snap.generation)
	};
	audit::version(Some(generation));
	Ok(generation)
}

#[cfg(test)]
mod tests {
	use super::*;

	fn actor(id: &str) -> Principal {
		Principal {
			subject: Some(id.into()),
			issued_at: None,
			platform_admin: false,
			audit: false,
			audit_export: false,
			audit_delete: false,
			own_logs: false,
			own_budgets: false,
		}
	}

	fn directory() -> Directory {
		let mut d = Directory {
			issuer: "issuer".into(),
			..Default::default()
		};
		for id in ["owner", "manager", "member", "reader", "outside"] {
			d.users.push(User {
				id: id.into(),
				name: id.into(),
			});
		}
		for id in ["a", "b"] {
			let members = if id == "a" {
				vec!["manager", "member", "reader"]
			} else {
				vec!["outside", "member"]
			};
			d.organizations.push(Organization {
				provisioner: None,
				id: id.into(),
				name: id.into(),
				admins: if id == "a" {
					vec!["owner".into()]
				} else {
					vec![]
				},
				members: members.iter().map(|s| s.to_string()).collect(),
				allowed_models: vec![],
			});
			d.workspaces.push(Workspace {
				organization: id.into(),
				id: "same".into(),
				name: id.into(),
				allowed_models: vec![],
			});
			for user in members {
				let role = match user {
					"manager" => Role::WorkspaceAdmin,
					"reader" => Role::Viewer,
					_ => Role::Developer,
				};
				d.bindings.push(Binding {
					expires_at: None,
					scope: TenantScope {
						organization: id.into(),
						workspace: "same".into(),
						user: user.into(),
					},
					role,
					allowed_models: vec![],
				});
			}
		}
		d.validate().unwrap();
		d
	}

	#[test]
	fn revocation_cannot_be_undone_by_an_old_invitation() {
		let mut d = directory();
		let root = Principal {
			platform_admin: true,
			..actor("root")
		};
		let owner = actor("owner");
		let binding = d.bindings.remove(2);
		let invite = Change::ProposeAccess {
			invitation: true,
			binding: binding.clone(),
			hours: None,
		};
		edit(&mut d, &owner, invite).unwrap();
		let mut org = d.organizations[0].clone();
		org.members.retain(|id| id != "reader");
		let mut removed = d.clone();
		edit(&mut removed, &root, Change::SaveOrganization { value: org }).unwrap();
		assert!(removed.pending.is_empty());
		let mut direct = d.clone();
		edit(&mut direct, &owner, Change::SaveBinding { value: binding }).unwrap();
		assert!(direct.pending.is_empty());
		let group = serde_json::from_value(
			json!({"organization":"a","id":"ops","name":"Ops","kind":"group","members":["reader"],
            "grants":[{"workspace":"same","role":"viewer","allowedModels":[]}]}),
		)
		.unwrap();
		edit(&mut d, &owner, Change::SaveGroup { value: group }).unwrap();
		assert!(d.pending.is_empty());
	}

	#[test]
	fn expired_roles_no_longer_manage_or_issue() {
		let mut d = directory();
		d.bindings[0].expires_at = Some(1);
		let who = actor("manager");
		let perms = who.permissions(&d);
		assert!(!perms.space_admin("a", "same"));
		assert!(!perms.can_issue(&d.bindings[0].scope));
		assert_eq!(who.view(&d, &[], 1, true, &[])["workspaces"], json!([]));
		assert_eq!(
			d.tenancy()["organizations"][0]["workspaces"][0]["users"][0]["expiresAt"],
			1
		);
	}

	#[test]
	fn inherited_roles_are_scoped_and_never_persisted_as_direct_grants() {
		let mut d = directory();
		let owner = actor("owner");
		let group = |id: &str, parent: Option<&str>, members: Vec<&str>| -> Group {
			serde_json::from_value(json!({"organization":"a","id":id,"name":id,"kind":"department",
            "parent":parent,"members":members,"grants":if parent.is_none() {json!([{"workspace":"same","role":"workspaceAdmin","allowedModels":["team/fast"]}])}else{json!([])}})).unwrap()
		};
		let save = |d: &mut Directory, value| edit(d, &owner, Change::SaveGroup { value });
		save(&mut d, group("org", None, vec![])).unwrap();
		save(&mut d, group("team", Some("org"), vec!["member"])).unwrap();
		let mut admin = actor("platform");
		admin.platform_admin = true;
		let mut duplicate = group("copy", None, vec!["owner"]);
		duplicate.grants[0].role = Role::Developer;
		duplicate.grants[0].allowed_models.clear();
		let mut existing = d.bindings[1].clone();
		existing.scope.user = "owner".into();
		edit(&mut d, &admin, Change::SaveBinding { value: existing }).unwrap();
		assert!(save(&mut d.clone(), duplicate).is_err());
		let view = owner.view(&d, &[], 1, true, &[]);
		assert_eq!(view["inherited"], json!([d.bindings[1].scope]));
		let member = actor("member");
		assert!(member.permissions(&d).space_admin("a", "same"));
		assert!(!member.permissions(&d).space_admin("b", "same"));
		assert_eq!(member.view(&d, &[], 1, true, &[])["groups"], json!([]));
		assert_eq!(d.bindings[1].role, Role::Developer);
		assert_eq!(d.effective()[1].allowed_models, ["team/fast"]);
		assert!(save(&mut d.clone(), group("org", Some("team"), vec![])).is_err());
		assert!(save(&mut d.clone(), group("team", Some("org"), vec!["outside"])).is_err());
		assert!(save(&mut d.clone(), group("team", Some("org"), vec!["owner"])).is_err());
		assert!(
			edit(
				&mut d.clone(),
				&member,
				Change::RemoveGroup {
					organization: "a".into(),
					id: "team".into()
				}
			)
			.is_err()
		);
		edit(
			&mut d,
			&owner,
			Change::RemoveGroup {
				organization: "a".into(),
				id: "team".into(),
			},
		)
		.unwrap();
		assert!(!member.permissions(&d).space_admin("a", "same"));
		assert!(d.effective()[1].allowed_models.is_empty());
	}

	#[test]
	fn resuming_requires_fresh_claims_and_does_not_restore_removed_grants() {
		let mut d = directory();
		let root = Principal {
			platform_admin: true,
			..actor("root")
		};
		let mut user = actor("member");
		let id = "member".to_string();
		let scope = TenantScope {
			organization: "a".into(),
			workspace: "same".into(),
			user: id.clone(),
		};
		edit(&mut d, &root, Change::SuspendUser { id: id.clone() }).unwrap();
		assert!(user.check_session(&d).is_err());
		assert!(actor("reader").check_session(&d).is_ok());
		edit(
			&mut d,
			&root,
			Change::RemoveBinding {
				scope: scope.clone(),
			},
		)
		.unwrap();
		edit(&mut d, &root, Change::ResumeUser { id: id.clone() }).unwrap();
		assert!(!d.effective().iter().any(|b| b.scope == scope));
		assert!(
			d.effective()
				.iter()
				.any(|b| b.scope.user == id && b.scope.organization == "b")
		);
		assert!(user.check_session(&d).is_err());
		user.issued_at = Some(d.revoked_through[&id]);
		assert!(user.check_session(&d).is_err());
		d.revoked_through.insert(id, 1);
		user.issued_at = Some(2);
		assert!(user.check_session(&d).is_ok());
	}

	#[test]
	fn transfer_organization_before_removing_the_last_admin() {
		let mut d = directory();
		let root = Principal {
			platform_admin: true,
			..actor("root")
		};
		let mut org = d.organizations[0].clone();
		org.admins.clear();
		assert!(
			edit(
				&mut d,
				&root,
				Change::SaveOrganization { value: org.clone() }
			)
			.is_err()
		);
		let offboard = || Change::OffboardUser { id: "owner".into() };
		assert!(edit(&mut d, &root, offboard()).is_err());
		edit(&mut d, &root, Change::SuspendUser { id: "owner".into() }).unwrap();
		assert!(d.suspended.contains("owner"));
		org.admins = vec!["member".into()];
		d.suspended.insert("member".into());
		assert!(
			edit(
				&mut d,
				&root,
				Change::SaveOrganization { value: org.clone() }
			)
			.is_err()
		);
		d.suspended.remove("member");
		edit(&mut d, &root, Change::SaveOrganization { value: org }).unwrap();
		edit(&mut d, &root, offboard()).unwrap();
		assert!(actor("member").permissions(&d).org_admin("a"));
		assert!(!actor("member").permissions(&d).org_admin("b"));
	}

	#[test]
	fn archive_requires_an_empty_scope_and_reserves_its_id() {
		let mut d = directory();
		let owner = actor("owner");
		let admin = Principal {
			platform_admin: true,
			..actor("root")
		};
		let workspace = d.workspaces[0].clone();
		let org = d.organizations[0].clone();
		let remove = || Change::RemoveWorkspace {
			organization: "a".into(),
			id: "same".into(),
		};
		assert!(edit(&mut d, &owner, remove()).is_err());
		assert!(d.archived.is_empty());
		d.bindings.retain(|b| b.scope.organization != "a");
		d.validate().unwrap();
		assert!(edit(&mut d, &actor("outside"), remove()).is_err());
		edit(&mut d, &owner, remove()).unwrap();
		assert_eq!(d.workspaces[0].organization, "b");
		assert!(edit(&mut d, &owner, Change::SaveWorkspace { value: workspace }).is_err());
		assert_eq!(
			owner.view(&d, &[], 3, true, &[])["archived"][0]["workspace"],
			"same"
		);
		assert_eq!(
			actor("member").view(&d, &[], 3, true, &[])["archived"],
			json!([])
		);
		let remove_org = || Change::RemoveOrganization { id: "a".into() };
		assert!(edit(&mut d, &admin, remove_org()).is_err());
		d.organizations[0].members.clear();
		edit(&mut d, &admin, remove_org()).unwrap();
		let mut reloaded: Directory = serde_json::from_value(serde_json::to_value(d).unwrap()).unwrap();
		assert_eq!(reloaded.archived.len(), 2);
		assert!(
			edit(
				&mut reloaded,
				&admin,
				Change::SaveOrganization { value: org }
			)
			.is_err()
		);
	}

	#[test]
	fn same_workspace_name_is_not_an_authority_boundary() {
		let d = directory();
		for id in ["owner", "manager", "reader"] {
			let view = actor(id).view(&d, &[], 3, true, &[]);
			assert_eq!(view["workspaces"].as_array().unwrap().len(), 1);
			assert!(!view.to_string().contains("outside"));
			assert!(!actor(id).permissions(&d).space_admin("b", "same"));
		}
		let member = actor("member").view(&d, &[], 3, true, &[]);
		assert_eq!(member["bindings"].as_array().unwrap().len(), 2);
		assert_eq!(member["users"].as_array().unwrap().len(), 1);
		assert_eq!(
			actor("unknown").view(&d, &[], 3, true, &[])["organizations"],
			json!([])
		);
		assert_eq!(
			actor("owner").view(&d, &[], 3, true, &[])["permissions"]["issueKeys"],
			json!([])
		);
	}

	#[test]
	fn workspace_admin_cannot_promote_or_overwrite_admin() {
		let mut d = directory();
		let who = actor("manager");
		let mut value = d.bindings[1].clone();
		assert!(who.permissions(&d).can_manage(&value));
		value.role = Role::WorkspaceAdmin;
		assert!(edit(&mut d, &who, Change::SaveBinding { value }).is_err());
		let mut value = d.bindings[0].clone();
		value.role = Role::Developer;
		assert!(
			edit(
				&mut d,
				&who,
				Change::SaveBinding {
					value: value.clone()
				}
			)
			.is_err()
		);
		assert!(edit(&mut d, &actor("owner"), Change::SaveBinding { value }).is_ok());
		assert!(!who.permissions(&d).space_admin("a", "same"));
		assert!(
			edit(
				&mut d,
				&who,
				Change::RemoveUser {
					id: "outside".into()
				}
			)
			.is_err()
		);
	}

	#[test]
	fn organization_admin_needs_another_grantor() {
		let mut d = directory();
		let who = actor("owner");
		let mut grant = d.bindings[1].clone();
		grant.scope.user = "owner".into();
		grant.allowed_models = vec!["team/fast".into()];
		assert!(
			edit(
				&mut d,
				&who,
				Change::SaveBinding {
					value: grant.clone()
				}
			)
			.is_err()
		);
		let root = Principal {
			subject: None,
			issued_at: None,
			platform_admin: true,
			audit: true,
			audit_export: true,
			audit_delete: false,
			own_logs: false,
			own_budgets: false,
		};
		assert!(
			edit(
				&mut d,
				&root,
				Change::SaveBinding {
					value: grant.clone()
				}
			)
			.is_ok()
		);
		assert!(who.permissions(&d).can_issue(&grant.scope));
		grant.role = Role::WorkspaceAdmin;
		assert!(edit(&mut d, &who, Change::SaveBinding { value: grant }).is_err());
		let mut space = d.workspaces[0].clone();
		space.allowed_models = vec!["team/*".into()];
		assert!(
			edit(
				&mut d,
				&who,
				Change::SaveWorkspace {
					value: space.clone()
				}
			)
			.is_err()
		);
		assert!(
			edit(
				&mut d,
				&root,
				Change::SaveWorkspace {
					value: space.clone()
				}
			)
			.is_ok()
		);
		space.allowed_models.clear();
		assert!(edit(&mut d, &who, Change::SaveWorkspace { value: space }).is_ok());
		assert_eq!(
			who.view(&d, &[], 1, false, &[])["permissions"]["issueKeys"],
			json!([])
		);
	}

	#[test]
	fn directory_view_excludes_unrelated_members_at_scale() {
		let mut d = directory();
		let mut other = d.bindings.last().unwrap().clone();
		for i in 0..10000 {
			other.scope.user = format!("u-{i}");
			d.bindings.push(other.clone());
		}
		assert_eq!(
			actor("member").view(&d, &[], 1, true, &[])["bindings"]
				.as_array()
				.unwrap()
				.len(),
			2
		);
		assert_eq!(
			actor("unknown").view(&d, &[], 1, true, &[])["bindings"],
			json!([])
		);
	}

	#[test]
	fn self_service_keys_are_scoped_and_redacted() {
		let d = directory();
		let s = &d.bindings[1].scope;
		assert!(actor("member").permissions(&d).can_issue(s));
		assert!(!actor("manager").permissions(&d).can_issue(s));
		assert!(
			!actor("reader")
				.permissions(&d)
				.can_issue(&d.bindings[2].scope)
		);
		let row = ConfigResource {
			kind: Kind::LlmApiKey,
			id: "id".into(),
			uid: None,
			value: json!({"scope":s,"metadata":{"name":"demo"},"key":"private"}),
			revision: 1,
			created_at: chrono::Utc::now(),
			updated_at: chrono::Utc::now(),
			result: None,
		};
		let mut nested = row.clone();
		nested.id = "fallback".into();
		nested.value["metadata"]["name"] = json!({"nested":"confidential"});
		let rows = [row, nested];
		let view = actor("member").view(&d, &rows, 1, true, &[]);
		assert_eq!(view["keys"][0]["name"], "demo");
		assert_eq!(view["keys"][1]["name"], "fallback");
		assert!(!view.to_string().contains("confidential"));
		assert!(!view.to_string().contains("private"));
		assert_eq!(
			actor("outside").view(&d, &rows, 1, true, &[])["keys"],
			json!([])
		);
	}

	#[test]
	fn verified_subject_and_issuer_required_even_with_headers() {
		let cfg = ManagementRbac {
			issuer: "issuer".into(),
			admins: vec!["root".into()],
			policies: vec![],
		};
		let mut req = axum::http::Request::builder()
			.uri("/api/config/raw")
			.header("x-user", "root")
			.body(crate::http::Body::empty())
			.unwrap();
		assert!(authenticate(&cfg, &req).is_err());
		for (issuer, sub, ok) in [
			("other", "root", false),
			("issuer", "reader", false),
			("issuer", "root", true),
		] {
			req.extensions_mut().insert(crate::http::jwt::Claims {
				inner: json!({"iss":issuer,"sub":sub}).as_object().unwrap().clone(),
				jwt: "test".into(),
			});
			assert_eq!(authenticate(&cfg, &req).is_ok(), ok);
		}
		let mut dir = directory();
		dir.revoked_through.insert("root".into(), 10);
		req
			.extensions_mut()
			.get_mut::<crate::http::jwt::Claims>()
			.unwrap()
			.inner
			.insert("iat".into(), json!(11));
		for (login_iat, allowed) in [(None, false), (Some(9), false), (Some(11), true)] {
			req
				.extensions_mut()
				.insert(crate::http::oidc::AuthenticatedSession {
					can_logout: true,
					login_iat,
				});
			assert_eq!(
				authenticate(&cfg, &req)
					.unwrap()
					.check_session(&dir)
					.is_ok(),
				allowed
			);
		}
	}
}
