//! SCIM core users and groups. Membership is directory-owned, grants stay administrator-owned.
use super::*;
use crate::rbac::{GroupKind, Provisioned, valid};
use axum::http::Method;

#[derive(Deserialize)]
pub(in crate::ui) struct Target {
	organization: String,
	kind: String,
	id: Option<String>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
pub(in crate::ui) struct List {
	filter: Option<String>,
	start_index: Option<usize>,
	count: Option<usize>,
}

// RFC 7644 §3.12. Do not echo submitted identity data or storage errors.
pub(in crate::ui) async fn errors(path: axum::extract::MatchedPath, res: Response) -> Response {
	let status = res.status();
	if status.is_success() || !path.as_str().starts_with("/api/scim/") {
		return res;
	}
	let mut error = json!({"schemas":["urn:ietf:params:scim:api:messages:2.0:Error"],
		"status":status.as_str(),"detail":status.canonical_reason().unwrap_or("SCIM request failed")});
	if status == StatusCode::BAD_REQUEST {
		error["scimType"] = json!("invalidValue");
	}
	if status == StatusCode::PRECONDITION_REQUIRED {
		error["detail"] = json!("Read the group and send its ETag with If-Match");
	}
	let mut response = (
		status,
		[
			("content-type", "application/scim+json"),
			("cache-control", "no-store"),
		],
		Json(error),
	)
		.into_response();
	for header in ["x-agentgateway-audit-id", "x-agentgateway-audit-incomplete"] {
		if let Some(value) = res.headers().get(header) {
			response.headers_mut().insert(header, value.clone());
		}
	}
	response
}

fn fields(value: &Value, allowed: &[&str]) -> Result<(), ErrorResponse> {
	let map = value.as_object().ok_or_else(invalid)?;
	if map.keys().all(|key| allowed.contains(&key.as_str())) {
		Ok(())
	} else {
		Err(invalid())
	}
}

fn invalid() -> ErrorResponse {
	ErrorResponse::Status(
		StatusCode::BAD_REQUEST,
		"Invalid or unsupported SCIM operation".into(),
	)
}
fn conflict() -> ErrorResponse {
	ErrorResponse::Status(
		StatusCode::CONFLICT,
		"Identity already assigned or managed elsewhere".into(),
	)
}
fn missing() -> ErrorResponse {
	ErrorResponse::Status(StatusCode::NOT_FOUND, "Unknown directory resource".into())
}

fn resource(
	dir: &Directory,
	org: &Organization,
	entry: &Provisioned,
) -> Result<Value, ErrorResponse> {
	let mut value = if let Some(sub) = &entry.subject {
		let user = dir
			.users
			.iter()
			.find(|u| u.id == *sub)
			.ok_or_else(missing)?;
		json!({"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"userName":sub,"displayName":user.name,
            "active":org.members.contains(sub)})
	} else {
		let group = dir
			.groups
			.iter()
			.find(|g| g.organization == org.id && g.id == entry.id)
			.ok_or_else(missing)?;
		let members: HashSet<_> = group.members.iter().collect();
		let ids: Vec<_> = dir
			.provisioned
			.iter()
			.filter(|p| {
				p.organization == org.id && p.subject.as_ref().is_some_and(|s| members.contains(s))
			})
			.map(|p| json!({"value":p.id}))
			.collect();
		json!({"schemas":["urn:ietf:params:scim:schemas:core:2.0:Group"],"displayName":group.name,"members":ids})
	};
	value["id"] = json!(entry.id);
	if !entry.emails.is_empty() {
		value["emails"] = json!(entry.emails);
	}
	if let Some(id) = &entry.external_id {
		value["externalId"] = json!(id);
	}
	Ok(value)
}

fn member_id<'a>(item: &'a Value, seen: &mut HashSet<&'a str>) -> Result<&'a str, ErrorResponse> {
	fields(item, &["value", "display", "$ref", "type"])?;
	let id = item["value"].as_str().ok_or_else(invalid)?;
	if !seen.insert(id) || item.get("type").is_some_and(|t| t != "User") {
		return Err(invalid());
	}
	Ok(id)
}

fn patch(mut current: Value, body: &Value) -> Result<Value, ErrorResponse> {
	fields(body, &["schemas", "Operations"])?;
	let operations = body["Operations"]
		.as_array()
		.filter(|ops| !ops.is_empty())
		.ok_or_else(invalid)?;
	for op in operations {
		fields(op, &["op", "path", "value"])?;
		let action = op["op"].as_str().ok_or_else(invalid)?.to_ascii_lowercase();
		let path = op
			.get("path")
			.map_or(Ok(""), |v| v.as_str().ok_or_else(invalid))?;
		let value = &op["value"];
		match (action.as_str(), path) {
			("replace", "emails") => current[path] = value.clone(),
			("remove", "emails") => current[path] = json!([]),
			("add", "emails") => {
				if current.get(path).is_none() {
					current[path] = json!([]);
				}
				let items = current[path].as_array_mut().ok_or_else(invalid)?;
				for item in value.as_array().ok_or_else(invalid)? {
					// Canonicalize omitted and null optional fields before comparing retries.
					let email: crate::rbac::ScimEmail =
						serde_json::from_value(item.clone()).map_err(|_| invalid())?;
					let email = json!(email);
					if !items.contains(&email) {
						items.push(email);
					}
				}
			},
			("replace" | "add", "active" | "displayName") => current[path] = value.clone(),
			("replace" | "add", "") => {
				for (name, v) in value.as_object().ok_or_else(invalid)? {
					if !matches!(
						name.as_str(),
						"active" | "displayName" | "members" | "emails"
					) || (action == "add" && matches!(name.as_str(), "members" | "emails"))
					{
						return Err(invalid());
					}
					current[name] = v.clone();
				}
			},
			("replace", "members") => current[path] = value.clone(),
			("add" | "remove", "members") => {
				let members = current[path].as_array_mut().ok_or_else(invalid)?;
				let mut seen = HashSet::new();
				for item in value.as_array().ok_or_else(invalid)? {
					let id = member_id(item, &mut seen)?;
					match members.iter().position(|member| member["value"] == id) {
						Some(i) if action == "remove" => {
							members.remove(i);
						},
						None if action == "remove" => return Err(invalid()),
						None => members.push(item.clone()),
						Some(_) => {},
					}
				}
			},
			("remove", filter) => {
				let quoted = filter
					.strip_prefix("members[value eq ")
					.and_then(|s| s.strip_suffix(']'))
					.ok_or_else(invalid)?;
				let id: String = serde_json::from_str(quoted).map_err(|_| invalid())?;
				let members = current["members"].as_array_mut().ok_or_else(invalid)?;
				let position = members
					.iter()
					.position(|m| m["value"] == id)
					.ok_or_else(invalid)?;
				members.remove(position);
			},
			_ => return Err(invalid()),
		}
	}
	Ok(current)
}

pub(super) fn sync_user(
	dir: &mut Directory,
	org: usize,
	entry: &Provisioned,
	body: &Value,
	method: &Method,
) -> Result<(), ErrorResponse> {
	let sub = entry.subject.as_ref().ok_or_else(invalid)?;
	let organization = &dir.organizations[org];
	let shared = dir
		.organizations
		.iter()
		.any(|o| o.id != organization.id && (o.members.contains(sub) || o.admins.contains(sub)));
	if organization.admins.contains(sub) {
		return Err(conflict());
	}
	let delete = method == Method::DELETE;
	let active = !delete
		&& body.get("active").map_or(
			Ok(method == Method::POST || organization.members.contains(sub)),
			|v| v.as_bool().ok_or_else(invalid),
		)?;
	if !delete {
		if body["userName"] != sub.as_str() || body.get("members").is_some() {
			return Err(invalid());
		}
		let name = body
			.get("displayName")
			.map_or(Some(sub.as_str()), Value::as_str)
			.filter(|s| valid(s))
			.ok_or_else(invalid)?;
		if let Some(user) = dir.users.iter_mut().find(|u| u.id == *sub) {
			if method == Method::POST || (shared && name != user.name) {
				return Err(conflict());
			}
			user.name = name.to_owned();
		} else {
			dir.users.push(User {
				id: sub.clone(),
				name: name.into(),
			});
		}
	}
	let org = &mut dir.organizations[org];
	if active {
		if !org.members.contains(sub) {
			require(!dir.suspended.contains(sub))?;
			org.members.push(sub.clone());
		}
	} else {
		org.members.retain(|u| u != sub);
		dir
			.pending
			.retain(|r| r.binding.scope.organization != org.id || r.binding.scope.user != *sub);
		for group in dir.groups.iter_mut().filter(|g| g.organization == org.id) {
			group.members.retain(|u| u != sub);
		}
		dir
			.bindings
			.retain(|b| b.scope.organization != org.id || b.scope.user != *sub);
		if delete && !shared && !dir.suspended.contains(sub) {
			dir.users.retain(|u| u.id != *sub);
		}
	}
	Ok(())
}

fn sync_group(
	dir: &mut Directory,
	org: usize,
	entry: &Provisioned,
	body: &Value,
	method: &Method,
	versioned: bool,
) -> Result<(), ErrorResponse> {
	let organization = &dir.organizations[org];
	let same = |g: &Group| g.organization == organization.id && g.id == entry.id;
	if method == Method::DELETE {
		dir.groups.retain(|g| !same(g));
		return Ok(());
	}
	if body.get("active").is_some() || body.get("userName").is_some() {
		return Err(invalid());
	}
	let name = body["displayName"]
		.as_str()
		.filter(|s| valid(s))
		.ok_or_else(invalid)?;
	if dir
		.groups
		.iter()
		.any(|g| g.organization == organization.id && g.id != entry.id && g.name == name)
	{
		return Err(conflict());
	}
	let mut members = Vec::new();
	if let Some(items) = body.get("members") {
		let mut seen = HashSet::new();
		for item in items.as_array().ok_or_else(invalid)? {
			let id = member_id(item, &mut seen)?;
			let sub = dir
				.provisioned
				.iter()
				.find(|p| p.organization == organization.id && p.id == id)
				.and_then(|p| p.subject.as_ref())
				.filter(|s| organization.members.contains(s))
				.ok_or_else(invalid)?;
			members.push(sub.clone());
		}
	}
	if let Some(g) = dir.groups.iter_mut().find(|g| same(g)) {
		// Never let a delayed full replacement silently re-grant a removed membership.
		if !versioned && members.iter().any(|id| !g.members.contains(id)) {
			return Err(ErrorResponse::Status(
				StatusCode::PRECONDITION_REQUIRED,
				"Read the group and send its ETag with If-Match".into(),
			));
		}
		g.name = name.into();
		g.members = members;
	} else {
		dir.groups.push(Group {
			organization: organization.id.clone(),
			id: entry.id.clone(),
			kind: GroupKind::Group,
			name: name.into(),
			members,
			parent: None,
			grants: Vec::new(),
		});
	}
	Ok(())
}

fn response(status: StatusCode, mut value: Value, version: i64) -> Response {
	let etag = format!("W/\"{version}\"");
	if value.get("id").is_some() {
		value["meta"] = json!({"version":etag});
	}
	(
		status,
		[
			("content-type", "application/scim+json".to_owned()),
			("cache-control", "no-store".into()),
			("etag", etag),
		],
		Json(value),
	)
		.into_response()
}

pub(in crate::ui) async fn serve(
	State(app): State<App>,
	principal: Option<Extension<Principal>>,
	Path(target): Path<Target>,
	Query(list): Query<List>,
	method: Method,
	headers: HeaderMap,
	body: axum::body::Bytes,
) -> Result<Response, ErrorResponse> {
	let Extension(who) = principal.ok_or_else(denied)?;
	let actor = who.subject.as_deref().ok_or_else(denied)?;
	let write = !method.is_safe();
	let (store, snap, mut dir) = load(&app, write).await?;
	who.check_session(&dir)?;
	let index = dir
		.organizations
		.iter()
		.position(|o| o.id == target.organization && o.provisioner.as_deref() == Some(actor))
		.ok_or_else(denied)?;
	let org = &dir.organizations[index];
	let user = match target.kind.as_str() {
		"Users" => true,
		"Groups" => false,
		_ => return Err(missing()),
	};
	let mut records = dir
		.provisioned
		.iter()
		.filter(|p| p.organization == org.id && p.subject.is_some() == user);
	let version = snap.generation;
	let existing = target
		.id
		.as_ref()
		.map(|id| records.find(|p| p.id == *id).cloned().ok_or_else(missing))
		.transpose()?;
	if write {
		audit::target(
			"scimWrite",
			&target.kind,
			target.id.as_deref().unwrap_or_default(),
			&target.organization,
			"",
		);
	}
	if !write {
		if let Some(entry) = existing {
			return Ok(response(
				StatusCode::OK,
				resource(&dir, org, &entry)?,
				version,
			));
		}
		let filter = list
			.filter
			.as_ref()
			.map(|f| {
				let (field, quoted) = f.split_once(" eq ").ok_or_else(invalid)?;
				if !matches!(field, "userName" | "displayName" | "externalId" | "id") {
					return Err(invalid());
				}
				Ok((
					field,
					serde_json::from_str::<String>(quoted).map_err(|_| invalid())?,
				))
			})
			.transpose()?;
		let mut all = Vec::new();
		let start = list.start_index.unwrap_or(1).max(1);
		let count = list.count.unwrap_or(100).min(1000);
		let mut total = 0usize;
		for record in records {
			let value = resource(&dir, org, record)?;
			if filter.as_ref().is_some_and(|(k, v)| value[*k] != *v) {
				continue;
			}
			total += 1;
			if total >= start && all.len() < count {
				all.push(value);
			}
		}
		return Ok(response(
			StatusCode::OK,
			json!({"schemas":["urn:ietf:params:scim:api:messages:2.0:ListResponse"],
            "totalResults":total,"startIndex":start,"itemsPerPage":all.len(),"Resources":all}),
			version,
		));
	}
	app.ensure_writable()?;
	audit::version(Some(version));
	if let Some(expected) = headers.get("if-match")
		&& expected != format!("W/\"{version}\"").as_str()
	{
		return Err(ErrorResponse::Status(
			StatusCode::PRECONDITION_FAILED,
			"Directory changed".into(),
		));
	}
	if method != Method::DELETE
		&& !headers
			.get("content-type")
			.and_then(|h| h.to_str().ok())
			.and_then(|t| t.split(';').next())
			.is_some_and(|t| matches!(t.trim(), "application/scim+json" | "application/json"))
	{
		return Err(ErrorResponse::Status(
			StatusCode::UNSUPPORTED_MEDIA_TYPE,
			"Expected SCIM JSON".into(),
		));
	}
	let mut data: Value = if method == Method::DELETE {
		Value::Null
	} else {
		serde_json::from_slice(&body).map_err(|_| invalid())?
	};
	if let Some(id) = data.get("id")
		&& (target.id.is_none() || id.as_str() != target.id.as_deref())
	{
		return Err(invalid());
	}
	if let Some(schemas) = data.get("schemas") {
		let expected = if method == Method::PATCH {
			"urn:ietf:params:scim:api:messages:2.0:PatchOp"
		} else if user {
			"urn:ietf:params:scim:schemas:core:2.0:User"
		} else {
			"urn:ietf:params:scim:schemas:core:2.0:Group"
		};
		if *schemas != json!([expected]) {
			return Err(invalid());
		}
	}
	let mut entry = if let Some(entry) = existing {
		if let Some(external) = data.get("externalId")
			&& external.as_str() != entry.external_id.as_deref()
		{
			return Err(conflict());
		}
		if method == Method::PATCH {
			data = patch(resource(&dir, org, &entry)?, &data)?;
		}
		entry
	} else {
		let external_id = data
			.get("externalId")
			.map(|v| {
				v.as_str()
					.filter(|s| valid(s))
					.map(String::from)
					.ok_or_else(invalid)
			})
			.transpose()?;
		if external_id.is_some() && records.any(|p| p.external_id == external_id) {
			return Err(conflict());
		}
		let subject = if user {
			let sub = data["userName"]
				.as_str()
				.filter(|s| valid(s))
				.ok_or_else(invalid)?;
			require(
				!app
					.state
					.rbac
					.as_ref()
					.ok_or_else(denied)?
					.admins
					.iter()
					.any(|a| a == sub),
			)?;
			Some(sub.to_string())
		} else {
			None
		};
		Provisioned {
			organization: org.id.clone(),
			id: uuid::Uuid::new_v4().to_string(),
			external_id,
			emails: Vec::new(),
			subject,
		}
	};
	if method != Method::DELETE {
		if user {
			fields(
				&data,
				&[
					"schemas",
					"id",
					"userName",
					"displayName",
					"emails",
					"active",
					"externalId",
					"meta",
				],
			)?;
			if let Some(raw) = data.get("emails") {
				let emails: Vec<crate::rbac::ScimEmail> =
					serde_json::from_value(raw.clone()).map_err(|_| invalid())?;
				if emails.iter().filter(|e| e.primary == Some(true)).count() > 1
					|| emails.iter().any(|e| {
						!valid(&e.value)
							|| !e
								.value
								.split_once('@')
								.is_some_and(|(a, b)| !a.is_empty() && !b.is_empty() && !b.contains('@'))
							|| e.value.contains(char::is_whitespace)
							|| e.kind.as_ref().is_some_and(|k| !valid(k))
					}) {
					return Err(invalid());
				}
				entry.emails = emails;
			} else {
				entry.emails.clear();
			}
		} else {
			fields(
				&data,
				&[
					"schemas",
					"id",
					"displayName",
					"members",
					"externalId",
					"meta",
				],
			)?;
		}
		replace(&mut dir.provisioned, entry.clone(), |a, b| a.id == b.id);
	}
	let action = match method {
		Method::POST => "scimCreate",
		Method::DELETE => "scimDelete",
		_ if user => match data["active"].as_bool() {
			Some(false)
				if entry
					.subject
					.as_ref()
					.is_some_and(|sub| dir.organizations[index].members.contains(sub)) =>
			{
				"scimDeactivate"
			},
			Some(true)
				if entry
					.subject
					.as_ref()
					.is_some_and(|sub| !dir.organizations[index].members.contains(sub)) =>
			{
				"scimActivate"
			},
			_ => "scimUpdateUser",
		},
		_ => "scimUpdateGroup",
	};
	audit::target(action, &target.kind, &entry.id, &entry.organization, "");
	if user {
		sync_user(&mut dir, index, &entry, &data, &method)?;
		if let Some(b) = dir
			.sync
			.iter_mut()
			.find(|b| b.organization == entry.organization && !b.users.is_empty())
		{
			b.stale = true;
		}
	} else {
		sync_group(
			&mut dir,
			index,
			&entry,
			&data,
			&method,
			headers.contains_key("if-match"),
		)?;
	}
	if method == Method::DELETE {
		dir.provisioned.retain(|r| r.id != entry.id);
	}
	dir.validate().map_err(|_| invalid())?;
	let revoked = orphan_keys(&dir, &snap, &target.organization);
	audit::summary(format!(
		"{} {}. Revoke {} keys",
		method,
		action,
		revoked.len()
	));
	let version = commit(
		&app,
		&who,
		store,
		snap,
		vec![directory_write(&dir)?],
		None,
		revoked,
	)
	.await
	.map_err(|e| match e {
		ErrorResponse::GenerationConflict(_) if headers.contains_key("if-match") => {
			ErrorResponse::Status(StatusCode::PRECONDITION_FAILED, "Directory changed".into())
		},
		other => other,
	})?;
	if method == Method::DELETE {
		return Ok(StatusCode::NO_CONTENT.into_response());
	}
	let status = if method == Method::POST {
		StatusCode::CREATED
	} else {
		StatusCode::OK
	};
	Ok(response(
		status,
		resource(&dir, &dir.organizations[index], &entry)?,
		version,
	))
}
