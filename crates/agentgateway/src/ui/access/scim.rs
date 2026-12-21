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
	if let Some(id) = &entry.external_id {
		value["externalId"] = json!(id);
	}
	Ok(value)
}

fn patch(mut current: Value, body: &Value) -> Result<Value, ErrorResponse> {
	let operations = body["Operations"]
		.as_array()
		.filter(|ops| !ops.is_empty())
		.ok_or_else(invalid)?;
	for op in operations {
		let action = op["op"].as_str().ok_or_else(invalid)?.to_ascii_lowercase();
		let path = op["path"].as_str().unwrap_or_default();
		let value = &op["value"];
		match (action.as_str(), path) {
			("replace" | "add", "active" | "displayName") => current[path] = value.clone(),
			("replace" | "add", "") => {
				for (name, v) in value.as_object().ok_or_else(invalid)? {
					if !matches!(name.as_str(), "active" | "displayName" | "members")
						|| (action == "add" && name == "members")
					{
						return Err(invalid());
					}
					current[name] = v.clone();
				}
			},
			("replace", "members") => current[path] = value.clone(),
			("add" | "remove", "members") => {
				let members = current[path].as_array_mut().ok_or_else(invalid)?;
				for item in value.as_array().ok_or_else(invalid)? {
					let id = item["value"].as_str().ok_or_else(invalid)?;
					members.retain(|v| v["value"] != id);
					if action == "add" {
						members.push(item.clone());
					}
				}
			},
			("remove", filter) => {
				let quoted = filter
					.strip_prefix("members[value eq ")
					.and_then(|s| s.strip_suffix(']'))
					.ok_or_else(invalid)?;
				let id: String = serde_json::from_str(quoted).map_err(|_| invalid())?;
				current["members"]
					.as_array_mut()
					.ok_or_else(invalid)?
					.retain(|m| m["value"] != id);
			},
			_ => return Err(invalid()),
		}
	}
	Ok(current)
}

fn sync_user(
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
		for item in items.as_array().ok_or_else(invalid)? {
			let id = item["value"].as_str().ok_or_else(invalid)?;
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

fn response(status: StatusCode, value: Value, version: i64) -> Response {
	(
		status,
		[
			("content-type", "application/scim+json".to_owned()),
			("cache-control", "no-store".into()),
			("etag", format!("W/\"{version}\"")),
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
	let entry = if let Some(entry) = existing {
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
		let entry = Provisioned {
			organization: org.id.clone(),
			id: uuid::Uuid::new_v4().to_string(),
			external_id,
			subject,
		};
		dir.provisioned.push(entry.clone());
		entry
	};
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
	} else {
		sync_group(&mut dir, index, &entry, &data, &method)?;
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
	.await?;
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
