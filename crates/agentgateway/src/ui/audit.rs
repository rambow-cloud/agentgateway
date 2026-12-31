//! Management audit is independent of proxy logs. Only typed identifiers may
//! reach the event table. Never serialize a request, response or error here.
use super::*;
use crate::database::DatabasePool;
use crate::http::apikey::TenantScope;
use axum::extract::MatchedPath;
use serde::Deserialize;
use std::cell::RefCell;

#[derive(Default)]
struct Target {
	request_id: String,
	summary: String,
	resource_id: String,
	persistence: String,
	additional: Vec<Target>,
	action: String,
	resource: String,
	target: String,
	organization: String,
	workspace: String,
	generation: Option<i64>,
}

tokio::task_local! {
	static TARGET: RefCell<Target>;
}

pub(super) fn version(generation: Option<i64>) {
	let _ = TARGET.try_with(|v| v.borrow_mut().generation = generation);
}

pub(super) fn target(action: &str, resource: &str, id: &str, org: &str, workspace: &str) {
	let _ = TARGET.try_with(|v| {
		let mut t = v.borrow_mut();
		t.action = action.into();
		t.resource = resource.into();
		t.target = safe(id);
		t.organization = safe(org);
		t.workspace = safe(workspace);
	});
}

fn safe(s: &str) -> String {
	if crate::rbac::valid(s) {
		s.into()
	} else {
		String::new()
	}
}

pub(super) fn key(action: &str, scope: &TenantScope) {
	target(
		action,
		"llm.apiKey",
		&scope.user,
		&scope.organization,
		&scope.workspace,
	);
}

pub(super) fn persistence(state: &'static str) {
	let _ = TARGET.try_with(|v| v.borrow_mut().persistence = state.into());
}

pub(super) fn summary(change: String) {
	let _ = TARGET.try_with(|v| {
		let mut target = v.borrow_mut();
		if !target.summary.is_empty() {
			target.summary.push_str(". ");
		}
		target.summary.push_str(&change);
	});
}

pub(super) fn key_id(id: &str) {
	if uuid::Uuid::parse_str(id).is_ok() {
		let _ = TARGET.try_with(|v| v.borrow_mut().resource_id = id.into());
	}
}

fn describe(action: &str, kind: ConfigResourceKind, id: &str, value: &Value) -> Target {
	let mut t = Target {
		action: action.into(),
		resource: kind.as_str().into(),
		..Default::default()
	};
	if crate::config_store::is_api_key_kind(kind) {
		if uuid::Uuid::parse_str(id).is_ok() {
			t.resource_id = id.into();
		}
		if let Some(scope) = value
			.get("scope")
			.and_then(|s| serde_json::from_value::<TenantScope>(s.clone()).ok())
		{
			t.organization = safe(&scope.organization);
			t.workspace = safe(&scope.workspace);
			t.target = safe(&scope.user);
		}
	} else {
		t.target = safe(id)
	}
	t
}

fn record(mut first: Target, additional: Vec<Target>) {
	let _ = TARGET.try_with(|v| {
		let mut t = v.borrow_mut();
		first.request_id = std::mem::take(&mut t.request_id);
		first.generation = t.generation;
		first.additional = additional;
		*t = first;
	});
}

pub(super) fn resource(action: &str, kind: ConfigResourceKind, id: &str, value: &Value) {
	record(describe(action, kind, id, value), Vec::new());
}

pub(super) fn sync_subject(organization: &str, id: &str, action: &'static str) {
	let _ = TARGET.try_with(|v| {
		v.borrow_mut().additional.push(Target {
			action: "applySync".into(),
			resource: "directorySync".into(),
			organization: safe(organization),
			target: safe(id),
			summary: action.into(),
			..Default::default()
		});
	});
}

pub(super) fn organization_members(
	old: Option<&crate::rbac::Organization>,
	next: &crate::rbac::Organization,
) {
	let mut changes = std::collections::BTreeMap::new();
	for (i, org) in [old, Some(next)].into_iter().enumerate() {
		let Some(org) = org else { continue };
		for user in &org.members {
			changes.entry(user).or_insert(["none"; 2])[i] = "member";
		}
		for user in &org.admins {
			let role = &mut changes.entry(user).or_insert(["none"; 2])[i];
			*role = if matches!(*role, "member" | "administrator + member") {
				"administrator + member"
			} else {
				"administrator"
			};
		}
	}
	let _ = TARGET.try_with(|v| {
		let mut target = v.borrow_mut();
		for (id, [before, after]) in changes {
			if before != after {
				target.additional.push(Target {
					action: "saveOrganization".into(),
					resource: "organizationMember".into(),
					organization: safe(&next.id),
					target: safe(id),
					summary: format!("Organization role {before} → {after}"),
					..Default::default()
				});
			}
		}
	});
}

pub(super) fn onboard(
	users: &[crate::rbac::User],
	organization: &str,
	workspace: &str,
	role: crate::rbac::Role,
) {
	if !(1..=100).contains(&users.len()) {
		target("onboard", "membership", "", organization, workspace);
		return;
	}
	let mut entries = users.iter().map(|user| Target {
		action: "onboard".into(),
		resource: "membership".into(),
		target: safe(&user.id),
		organization: safe(organization),
		workspace: safe(workspace),
		summary: format!("Enroll as {role:?}"),
		..Default::default()
	});
	if let Some(first) = entries.next() {
		record(first, entries.collect());
	}
}

pub(super) fn batch(items: &[PreparedResource]) {
	let mut iter = items
		.iter()
		.map(|r| describe("upsert", r.kind, &r.id, &r.value));
	if let Some(first) = iter.next() {
		record(first, iter.collect());
	}
}

fn unavailable(_: sqlx::Error) -> ErrorResponse {
	ErrorResponse::Status(
		StatusCode::SERVICE_UNAVAILABLE,
		"Management audit storage unavailable".into(),
	)
}

// A pending event is durable before dispatch. On an interrupted request, it
// remains visible for reconciliation rather than falsely implying a rollback.
pub(super) async fn middleware(
	State(app): State<App>,
	req: axum::extract::Request,
	next: axum::middleware::Next,
) -> Result<Response, ErrorResponse> {
	let Some(cfg) = &app.state.rbac else {
		return Ok(next.run(req).await);
	};
	let Some(store) = &app.config_resource_store else {
		return Err(ErrorResponse::Status(
			StatusCode::FORBIDDEN,
			"Access denied".into(),
		));
	};
	let pool = store.pool();
	let route = req
		.extensions()
		.get::<MatchedPath>()
		.map(|p| p.as_str())
		.unwrap_or("management");
	let action = req.method().as_str().to_string();
	let mut details = Target {
		resource: route.to_owned(),
		action,
		// If-Match is client-controlled and can refer to a row revision.
		// Only a server-side snapshot or a committed result sets generation.
		generation: None,
		..Default::default()
	};
	let identity = req
		.extensions()
		.get::<crate::http::jwt::Claims>()
		.filter(|c| c.inner.get("iss").and_then(Value::as_str) == Some(cfg.issuer.as_str()))
		.and_then(|c| c.inner.get("sub")?.as_str())
		.filter(|s| crate::rbac::valid(s));
	let (origin, actor) = if req.extensions().get::<AdminListener>().is_some() {
		("admin", "local-admin")
	} else if let Some(sub) = identity {
		("idp", sub)
	} else {
		("anonymous", "unknown")
	};
	let actor = actor.to_owned();
	let id = uuid::Uuid::new_v4().to_string();
	details.request_id.clone_from(&id);
	let at = Utc::now().timestamp_millis();
	let write = matches!(
		*req.method(),
		axum::http::Method::PUT | axum::http::Method::PATCH | axum::http::Method::DELETE
	) || (req.method() == axum::http::Method::POST
		&& !route.starts_with("/api/logs/")
		&& !route.ends_with("/cel"))
		|| matches!(route, "/api/audit/export" | "/api/accounting/export");
	macro_rules! insert {
		($db:expr, $status:expr) => {
			sqlx::query("INSERT INTO agw_audit(id,issuer,occurred_ms,actor,origin,action,resource,generation,status,request_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)")
				.bind(&id).bind(&cfg.issuer).bind(at).bind(&actor).bind(origin)
				.bind(&details.action).bind(&details.resource).bind(details.generation).bind($status).bind(&id)
				.execute($db).await.map(|_|())
		};
	}
	if write {
		match &pool {
			DatabasePool::Postgres(p) => insert!(p, 0i64),
			DatabasePool::Sqlite(p) => insert!(p, 0i64),
		}
		.map_err(unavailable)?;
	}
	let (mut response, recorded) = TARGET
		.scope(RefCell::new(std::mem::take(&mut details)), async {
			let response = next.run(req).await;
			(response, TARGET.with(RefCell::take))
		})
		.await;
	details = recorded;
	let status = i64::from(response.status().as_u16());
	if !write && !matches!(status, 401 | 403) {
		return Ok(response);
	}
	macro_rules! finish {
		($db:expr) => {
			if write {
				async {
					let mut tx=$db.begin().await?;
					for (i,t) in std::iter::once(&details).chain(&details.additional).enumerate() {
						let event_id=if i==0{id.clone()}else{uuid::Uuid::new_v4().to_string()};
						sqlx::query("INSERT INTO agw_audit(id,issuer,occurred_ms,actor,origin,action,resource,target,organization,workspace,generation,status,request_id,resource_id,summary,persistence)
							VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
							ON CONFLICT(id) DO UPDATE SET action=excluded.action,resource=excluded.resource,target=excluded.target,
							organization=excluded.organization,workspace=excluded.workspace,generation=excluded.generation,
							status=excluded.status,resource_id=excluded.resource_id,summary=excluded.summary,persistence=excluded.persistence
							WHERE agw_audit.status=0")
							.bind(event_id).bind(&cfg.issuer).bind(at).bind(&actor).bind(origin)
							.bind(&t.action).bind(&t.resource).bind(&t.target).bind(&t.organization).bind(&t.workspace)
							.bind(details.generation).bind(status).bind(&id).bind(&t.resource_id).bind(&t.summary)
							.bind(&details.persistence).execute(&mut *tx).await?;
					}
					tx.commit().await
				}.await
			} else {insert!($db,status)}
		};
	}
	let result = match &pool {
		DatabasePool::Postgres(p) => finish!(p),
		DatabasePool::Sqlite(p) => finish!(p),
	};
	// Never encourage replay of a committed operation or discard a one-time key.
	if result.is_err() {
		tracing::error!(audit_id=%id,"management audit outcome unavailable");
		response
			.headers_mut()
			.insert("x-agentgateway-audit-incomplete", "true".parse().unwrap());
	}
	response
		.headers_mut()
		.insert("x-agentgateway-audit-id", id.parse().unwrap());
	Ok(response)
}

#[derive(Deserialize, Default)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(super) struct Filter {
	from: Option<i64>,
	to: Option<i64>,
	actor: Option<String>,
	resource: Option<String>,
	organization: Option<String>,
	workspace: Option<String>,
	before: Option<String>,
	limit: Option<i64>,
}

// Resolve from the authorization snapshot, never from an untrusted display claim.
// An audit grant alone must not grant access to other users' directory profiles.
#[derive(Default)]
pub(super) struct ActorNames(std::collections::HashMap<String, String>);

impl ActorNames {
	pub(super) fn visible(
		directory: crate::rbac::Directory,
		subject: Option<&str>,
		admin: bool,
		issuer: &str,
	) -> Self {
		if directory.issuer != issuer {
			return Self::default();
		}
		Self(
			directory
				.users
				.into_iter()
				.filter(|user| admin || subject == Some(user.id.as_str()))
				.map(|user| (user.id, user.name))
				.collect(),
		)
	}
}

#[derive(Serialize, sqlx_macros::FromRow)]
#[serde(rename_all = "camelCase")]
pub(super) struct Entry {
	request_id: String,
	resource_id: String,
	summary: String,
	persistence: String,
	pub(super) id: String,
	pub(super) occurred_ms: i64,
	actor: String,
	#[sqlx(skip)]
	#[serde(skip_serializing_if = "Option::is_none")]
	actor_name: Option<String>,
	origin: String,
	action: String,
	resource: String,
	target: String,
	organization: String,
	workspace: String,
	generation: Option<i64>,
	status: i64,
}

pub(super) async fn search(
	State(app): State<App>,
	principal: Option<Extension<access::Principal>>,
	names: Option<Extension<Arc<ActorNames>>>,
	path: MatchedPath,
	Query(filter): Query<Filter>,
) -> Result<Response, ErrorResponse> {
	let export = path.as_str() == "/api/audit/export";
	let denied = || ErrorResponse::Status(StatusCode::FORBIDDEN, "Access denied".into());
	let Extension(who) = principal.ok_or_else(denied)?;
	if !(if export { who.audit_export } else { who.audit }) {
		return Err(denied());
	}
	let issuer = &app.state.rbac.as_ref().ok_or_else(denied)?.issuer;
	let pool = app.config_resource_store()?.pool();
	let limit = filter
		.limit
		.unwrap_or(100)
		.clamp(1, if export { 1000 } else { 200 });
	let invalid = || ErrorResponse::Status(StatusCode::BAD_REQUEST, "Invalid audit filter".into());
	let (before, id) = if let Some(cursor) = &filter.before {
		let (time, id) = cursor.split_once(':').ok_or_else(invalid)?;
		(time.parse::<i64>().map_err(|_| invalid())?, id)
	} else {
		(i64::MAX, "")
	};
	if filter.from.zip(filter.to).is_some_and(|(a, b)| a > b) {
		return Err(invalid());
	}
	let current = TARGET
		.try_with(|v| v.borrow().request_id.clone())
		.unwrap_or_default();
	macro_rules! rows {
		($db:expr)=>{sqlx::query_as::<_,Entry>(
			"SELECT id,occurred_ms,actor,origin,action,resource,target,organization,workspace,generation,status,request_id,resource_id,summary,persistence FROM agw_audit
			WHERE issuer=$1 AND occurred_ms >= $2 AND occurred_ms <= $3
			AND actor=COALESCE($4,actor) AND resource=COALESCE($5,resource)
			AND organization=COALESCE($6,organization) AND workspace=COALESCE($7,workspace)
			AND (occurred_ms < $8 OR (occurred_ms=$8 AND id < $9))
			AND request_id <> $10 ORDER BY occurred_ms DESC,id DESC LIMIT $11")
			.bind(issuer).bind(filter.from.unwrap_or(0)).bind(filter.to.unwrap_or(i64::MAX))
			.bind(&filter.actor).bind(&filter.resource).bind(&filter.organization).bind(&filter.workspace)
			.bind(before).bind(id).bind(&current).bind(limit+1).fetch_all($db).await};
	}
	let rows = match &pool {
		DatabasePool::Postgres(p) => rows!(p),
		DatabasePool::Sqlite(p) => rows!(p),
	}
	.map_err(unavailable)?;
	let next = if rows.len() > limit as usize {
		let row = &rows[limit as usize - 1];
		Some(format!("{}:{}", row.occurred_ms, row.id))
	} else {
		None
	};
	let mut events: Vec<_> = rows.into_iter().take(limit as usize).collect();
	if !export && let Some(Extension(names)) = names {
		for row in &mut events {
			if row.origin == "idp" {
				row.actor_name = names.0.get(&row.actor).cloned();
			}
		}
	}
	let mut response = Json(serde_json::json!({"events":events,"next":next})).into_response();
	response
		.headers_mut()
		.insert("cache-control", "no-store".parse().unwrap());
	if export {
		response.headers_mut().insert(
			"content-disposition",
			"attachment; filename=management-audit.json"
				.parse()
				.unwrap(),
		);
	}
	Ok(response)
}

#[cfg(test)]
mod tests {
	use super::ActorNames;
	use crate::rbac::{Directory, User};

	#[test]
	fn names_are_current_and_scoped_to_issuer_and_viewer() {
		let mut dir = Directory {
			issuer: "issuer".into(),
			users: ["one", "two"]
				.into_iter()
				.map(|id| User {
					id: id.into(),
					name: "Sam".into(),
				})
				.collect(),
			..Default::default()
		};
		let own = ActorNames::visible(dir.clone(), Some("one"), false, "issuer");
		assert_eq!(own.0.len(), 1);
		assert_eq!(own.0["one"], "Sam");
		assert!(
			ActorNames::visible(dir.clone(), Some("one"), true, "other")
				.0
				.is_empty()
		);
		assert_eq!(
			ActorNames::visible(dir.clone(), None, true, "issuer")
				.0
				.len(),
			2
		);
		dir.users.pop();
		dir.users[0].name = "Lee".into();
		let updated = ActorNames::visible(dir, None, true, "issuer");
		assert_eq!(updated.0["one"], "Lee");
		assert!(!updated.0.contains_key("two"));
	}
}
