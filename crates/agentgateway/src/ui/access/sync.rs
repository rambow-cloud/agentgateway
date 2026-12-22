//! The SCIM service stages ordered pages. Only a platform administrator can
//! apply a complete batch, against the generation used for its preview.
use super::*;
use crate::rbac::{Provisioned, SyncBatch, SyncResult, SyncUser, valid};

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(in crate::ui) struct Page {
	pub organization: String,
	pub batch: u64,
	full: bool,
	offset: usize,
	total: usize,
	complete: bool,
	users: Vec<SyncUser>,
}

pub(super) fn stage(dir: &mut Directory, who: &Principal, page: Page) -> Result<(), ErrorResponse> {
	require(!who.platform_admin)?;
	let Page {
		organization,
		batch,
		full,
		offset,
		total,
		complete,
		users,
	} = page;
	require(
		dir
			.organizations
			.iter()
			.any(|o| o.id == organization && o.provisioner.as_deref().is_some_and(|id| who.is(id))),
	)?;
	let end = offset.saturating_add(users.len());
	if !(1..=9_007_199_254_740_991).contains(&batch)
		|| !(1..=200).contains(&users.len())
		|| total > 10_000
		|| end > total
		|| complete != (end == total)
		|| users
			.iter()
			.any(|u| !valid(&u.user_name) || !valid(&u.display_name))
	{
		return Err(conflict(
			"Invalid page, incomplete final page or empty scan.",
		));
	}
	let previous = dir.sync.iter().find(|b| b.organization == organization);
	if previous.is_none_or(|b| b.batch < batch) {
		if offset != 0 {
			return Err(conflict("Start a new batch at offset zero."));
		}
		let last = previous.and_then(|b| b.last.clone());
		replace(
			&mut dir.sync,
			SyncBatch {
				organization: organization.clone(),
				batch,
				full,
				total,
				users: vec![],
				last,
				stale: false,
			},
			|a, b| a.organization == b.organization,
		);
	}
	let b = dir
		.sync
		.iter_mut()
		.find(|b| b.organization == organization)
		.ok_or_else(denied)?;
	if b.batch != batch
		|| b.stale
		|| b.total != total
		|| b.full != full
		|| b.last.as_ref().is_some_and(|s| s.batch == batch)
	{
		return Err(conflict("Stale batch. Restart with a higher batch number."));
	}
	if b.users.get(offset..end) == Some(users.as_slice()) {
		return Ok(());
	}
	if offset != b.users.len() {
		return Err(conflict("Page does not match the saved checkpoint."));
	}
	let mut seen = HashSet::new();
	if !b
		.users
		.iter()
		.chain(&users)
		.all(|u| seen.insert(&u.user_name))
	{
		return Err(conflict("Duplicate identity in batch."));
	}
	b.users.extend(users);
	audit::summary(format!("Staged {end} of {total}"));
	Ok(())
}

#[derive(Serialize)]
struct Difference {
	#[serde(flatten)]
	user: SyncUser,
	action: &'static str,
	reason: Option<&'static str>,
}

fn plan(dir: &Directory, org: &Organization, b: &SyncBatch, admins: &[String]) -> Vec<Difference> {
	if b.stale || b.users.len() != b.total {
		return vec![];
	}
	let mut managed: HashSet<_> = dir
		.provisioned
		.iter()
		.filter(|e| e.organization == org.id)
		.filter_map(|e| e.subject.as_deref())
		.collect();
	let profiles: std::collections::HashMap<_, _> = dir.users.iter().map(|u| (&u.id, u)).collect();
	let members: HashSet<_> = org.members.iter().collect();
	let mut rows = vec![];
	for user in &b.users {
		let id = &user.user_name;
		let owned = managed.remove(id.as_str());
		let existing = profiles.get(id);
		let active = members.contains(id);
		if !owned && !user.active {
			continue;
		}
		let reason = if admins.contains(id)
			|| org.admins.contains(id)
			|| dir
				.organizations
				.iter()
				.any(|o| o.provisioner.as_ref() == Some(id))
		{
			Some("Protected account")
		} else if !owned && existing.is_some() {
			Some("Existing local or external account")
		} else if !active && user.active && dir.suspended.contains(id) {
			Some("Account suspended")
		} else if existing.is_some_and(|u| u.name != user.display_name)
			&& dir
				.organizations
				.iter()
				.any(|o| o.id != org.id && (o.members.contains(id) || o.admins.contains(id)))
		{
			Some("Shared profile cannot be renamed")
		} else {
			None
		};
		let action = if reason.is_some() {
			"Conflict"
		} else if !owned {
			"Create"
		} else if user.active != active {
			if user.active {
				"Activate"
			} else {
				"Deactivate"
			}
		} else if existing.is_some_and(|u| u.name != user.display_name) {
			"Rename"
		} else {
			continue;
		};
		rows.push(Difference {
			user: user.clone(),
			action,
			reason,
		});
	}
	// An incremental feed never treats an omitted user as a removal.
	if b.full {
		for u in &dir.users {
			if managed.contains(u.id.as_str()) && members.contains(&u.id) {
				let reason =
					(org.admins.contains(&u.id) || admins.contains(&u.id)).then_some("Protected account");
				rows.push(Difference {
					user: SyncUser {
						user_name: u.id.clone(),
						display_name: u.name.clone(),
						active: false,
					},
					action: if reason.is_some() {
						"Conflict"
					} else {
						"Deactivate"
					},
					reason,
				});
			}
		}
	}
	rows
}

pub(super) fn view(dir: &Directory, who: &Principal, admins: &[String]) -> Vec<Value> {
	dir
		.sync
		.iter()
		.filter_map(|b| {
			let org = dir.organizations.iter().find(|o| o.id == b.organization)?;
			let source = org.provisioner.as_deref()?;
			if !who.platform_admin && !who.is(source) {
				return None;
			}
			let rows = if who.platform_admin {
				plan(dir, org, b, admins)
			} else {
				vec![]
			};
			Some(json!({
				"organization": b.organization, "batch": b.batch, "received": b.users.len(),
				"total": b.total, "full": b.full, "stale": b.stale, "last": b.last, "changes": rows
			}))
		})
		.collect()
}

pub(super) fn apply(
	dir: &mut Directory,
	organization: &str,
	batch: u64,
	admins: &[String],
) -> Result<(), ErrorResponse> {
	let index = dir
		.organizations
		.iter()
		.position(|o| o.id == organization && o.provisioner.is_some())
		.ok_or_else(denied)?;
	let job = dir
		.sync
		.iter()
		.position(|b| b.organization == organization && b.batch == batch)
		.ok_or_else(denied)?;
	let b = &dir.sync[job];
	if b.stale || b.users.len() != b.total {
		return Err(conflict("An up-to-date, complete scan is required."));
	}
	let changes = plan(dir, &dir.organizations[index], b, admins);
	if changes.iter().any(|r| r.reason.is_some()) {
		return Err(conflict(
			"Resolve the listed conflicts before applying this batch.",
		));
	}
	let changed = changes.len();
	for row in changes {
		let u = row.user;
		let existing = dir
			.provisioned
			.iter()
			.find(|r| r.organization == organization && r.subject.as_ref() == Some(&u.user_name));
		let (entry, method) = if let Some(existing) = existing {
			(existing.clone(), axum::http::Method::PUT)
		} else {
			let e = Provisioned {
				organization: organization.into(),
				id: uuid::Uuid::new_v4().to_string(),
				external_id: None,
				emails: vec![],
				subject: Some(u.user_name.clone()),
			};
			dir.provisioned.push(e.clone());
			(e, axum::http::Method::POST)
		};
		scim::sync_user(dir, index, &entry, &json!(u), &method)?;
		audit::sync_subject(organization, &u.user_name, row.action);
	}
	dir.sync[job].users.clear();
	dir.sync[job].last = Some(SyncResult {
		batch,
		changed,
		completed_at: Utc::now().timestamp(),
	});
	audit::summary(format!("Applied {changed} changes"));
	Ok(())
}

// The Kubernetes directory gateway bounds responses to 8 MiB. Check the
// complete admin projection before committing either a preview or its results.
// Reserve room for differences in the authenticated admin's own permissions.
pub(super) fn check_capacity(
	dir: &Directory,
	snap: &config_store::Snapshot,
	admins: &[String],
) -> Result<(), ErrorResponse> {
	let admin = Principal::admin_listener();
	let projected = admin.view(dir, &snap.resources, snap.generation, true, admins);
	if serde_json::to_vec(&projected)
		.map_err(anyhow::Error::from)?
		.len()
		> 7 * 1024 * 1024
	{
		return Err(conflict(
			"Directory exceeds the shared UI response limit. Use smaller incremental batches or reduce directory size.",
		));
	}
	Ok(())
}
