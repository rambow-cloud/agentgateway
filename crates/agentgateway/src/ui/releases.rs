//! Platform-only release workflow. Changes are immutable full snapshots, so
//! review, publication and recovery all refer to exactly the same content.
use super::*;
use crate::config_store;
use crate::fleet::{self, Entry, Fleet};
use serde::Deserialize;
use serde_json::json;
use sqlx::{PgPool, Row};
use std::collections::HashSet;

fn conflict(message: &str) -> ErrorResponse {
	ErrorResponse::Status(StatusCode::CONFLICT, message.into())
}
fn denied() -> ErrorResponse {
	ErrorResponse::Status(
		StatusCode::FORBIDDEN,
		"Platform administrator required".into(),
	)
}
fn invalid(message: &str) -> ErrorResponse {
	ErrorResponse::Status(StatusCode::UNPROCESSABLE_ENTITY, message.into())
}
fn database(_: sqlx::Error) -> ErrorResponse {
	ErrorResponse::Status(
		StatusCode::SERVICE_UNAVAILABLE,
		"Fleet store unavailable".into(),
	)
}

fn context<'a>(
	app: &'a App,
	who: &access::Principal,
) -> Result<(&'a Fleet, ConfigResourceStore, PgPool), ErrorResponse> {
	if !who.platform_admin {
		return Err(denied());
	}
	let fleet = app.state.fleet.as_ref().ok_or_else(denied)?;
	let store = app.config_resource_store()?;
	let crate::database::DatabasePool::Postgres(pool) = store.pool() else {
		return Err(denied());
	};
	Ok((fleet, store, pool))
}

pub(super) async fn list(
	State(app): State<App>,
	who: Option<Extension<access::Principal>>,
) -> Result<impl IntoResponse, ErrorResponse> {
	let Extension(who) = who.ok_or_else(denied)?;
	let (fleet, _, pool) = context(&app, &who)?;
	let digest = fleet::baseline(&app.cfg()?.read_to_string().await?)?;
	let mut tx = pool
		.begin_with("BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY")
		.await
		.map_err(database)?;
	let (generation,head,content):(i64,Option<String>,Option<String>)=sqlx::query_as("SELECT m.generation, f.active_id, r.config_json FROM agw_fleet f JOIN agw_config_meta m ON m.id=f.id LEFT JOIN agw_releases r ON f.active_id=r.id WHERE f.id=1").fetch_one(&mut *tx).await.map_err(database)?;
	let active: Vec<Entry> =
		serde_json::from_str(content.as_deref().unwrap_or("[]")).map_err(anyhow::Error::from)?;
	let mut instances = Vec::new();
	for row in sqlx::query("SELECT *, (extract(epoch from now())*1000)::bigint-heartbeat_ms age FROM agw_fleet_instances WHERE heartbeat_ms > (extract(epoch from now())*1000)::bigint-86400000 ORDER BY gateway,started_ms DESC").fetch_all(&mut *tx).await.map_err(database)? {
        let baseline:String=row.get("baseline");
        let applied:Option<i64>=row.get("applied");
        let rejection:Option<String>=row.get("rejection");
        let status=if row.get::<i64,_>("age")>90000 {"Offline"}else if rejection.is_some() {"Rejected"}else if baseline!=digest {"Different config file"}else if applied!=Some(generation) {"Pending"}else{"Up to date"};
        instances.push(json!({"id":row.get::<String,_>("id"),"gateway":row.get::<String,_>("gateway"),"baseline":baseline,"status":status,"applied":applied,"rejection":rejection,
            "started":row.get::<i64,_>("started_ms"),"heartbeat":row.get::<i64,_>("heartbeat_ms"),"version":row.get::<String,_>("version")}));
    }
	let mut releases = Vec::new();
	for row in sqlx::query("SELECT id,created_ms,author,approver,executor,base_generation,deployed_generation,baseline,reason,rollback_of,config_json,discarded FROM agw_releases WHERE id=$1 OR deployed_generation IS NULL OR deployed_generation > $2-100 ORDER BY (id=$1) DESC,created_ms DESC LIMIT 100")
        .bind(&head).bind(generation).fetch_all(&mut *tx).await.map_err(database)?{
        let entries:Vec<Entry>=serde_json::from_str(row.get("config_json")).map_err(anyhow::Error::from)?;
        releases.push(json!({
            "id":row.get::<String,_>("id"),"created":row.get::<i64,_>("created_ms"),
            "author":row.get::<String,_>("author"),"approver":row.get::<Option<String>,_>("approver"),
            "executor":row.get::<Option<String>,_>("executor"),"base":row.get::<i64,_>("base_generation"),
            "deployed":row.get::<Option<i64>,_>("deployed_generation"),
            "rollbackOf":row.get::<Option<String>,_>("rollback_of"),"discarded":row.get::<bool,_>("discarded"),
            "reason":row.get::<String,_>("reason"),"entries":entries,"baseline":row.get::<String,_>("baseline")
        }));
    }
	tx.commit().await.map_err(database)?;
	Ok((
		[("cache-control", "no-store")],
		Json(
			json!({"fleet":fleet,"generation":generation,"baseline":digest,"head":head,"active":active,"instances":instances,"releases":releases}),
		),
	))
}

#[derive(Deserialize)]
#[serde(tag = "action", rename_all = "camelCase", deny_unknown_fields)]
pub(super) enum Change {
	Propose { entries: Vec<Entry>, reason: String },
	Approve { id: String },
	Publish { id: String },
	Discard { id: String },
	Rollback { id: String, reason: String },
}

async fn validate(
	app: &App,
	fleet: &Fleet,
	pool: &PgPool,
	rows: &[ConfigResource],
	active: &[Entry],
	entries: &[Entry],
	baseline: &str,
) -> Result<(), ErrorResponse> {
	let known: HashSet<String> =
		sqlx::query_scalar::<_, String>("SELECT DISTINCT gateway FROM agw_fleet_instances")
			.fetch_all(pool)
			.await
			.map_err(database)?
			.into_iter()
			.collect();
	if !known.contains(&fleet.gateway) {
		return Err(conflict("Waiting for gateway registration"));
	}
	let drift:Vec<String>=sqlx::query_scalar("SELECT DISTINCT gateway FROM agw_fleet_instances WHERE baseline<>$1 AND heartbeat_ms>(extract(epoch from now())*1000)::bigint-90000").bind(baseline).fetch_all(pool).await.map_err(database)?;
	for entry in entries {
		entry
			.validate(fleet, &known)
			.map_err(|e| invalid(&e.to_string()))?;
	}
	for gateway in drift {
		if !active
			.iter()
			.filter(|e| e.targets(&gateway))
			.eq(entries.iter().filter(|e| e.targets(&gateway)))
		{
			return Err(conflict("Target gateway runs a different file"));
		}
	}
	let source = app.cfg()?.read_to_string().await?;
	if fleet::baseline(&source)? != baseline {
		return Err(conflict("Gateway file changed"));
	}
	let public = crate::yaml::to_string(&fleet::traffic_base(&source)?)?;
	// Also validate the projection of a future gateway. A fleet-wide route
	// must never depend on a gateway-specific listener, even in a fleet of one.
	for gateway in known.iter().map(String::as_str).chain([""]) {
		let candidate = fleet::project(rows, entries, gateway).map_err(|e| invalid(&e.to_string()))?;
		// The management gateway can have a listener absent on every
		// traffic-only replica. Verify both variants of the same baseline.
		for base in [&source, &public] {
			let report = || {
				invalid(&format!(
					"Invalid configuration or missing dependency for {}",
					if gateway.is_empty() { "fleet" } else { gateway }
				))
			};
			let content =
				config_store::materialize_runtime_config(base, candidate.clone()).map_err(|_| report())?;
			validate_config_in_task(app, content)
				.await
				.map_err(|_| report())?;
		}
	}
	Ok(())
}

pub(super) async fn change(
	State(app): State<App>,
	who: Option<Extension<access::Principal>>,
	headers: HeaderMap,
	Json(change): Json<Change>,
) -> Result<impl IntoResponse, ErrorResponse> {
	let Extension(who) = who.ok_or_else(denied)?;
	let (fleet, store, pool) = context(&app, &who)?;
	// Local bootstrap is deliberately read-only here: distinct approvals
	// require stable, verified identities even when both use one gateway.
	let actor = who.subject.as_deref().ok_or_else(denied)?;
	access::check_subject(&who, &headers)?;
	app.ensure_writable()?;
	let fresh = uuid::Uuid::new_v4().to_string();
	let (action, id) = match &change {
		Change::Propose { .. } => ("propose", &fresh),
		Change::Approve { id } => ("approve", id),
		Change::Publish { id } => ("publish", id),
		Change::Discard { id } => ("discard", id),
		Change::Rollback { id, .. } => ("rollback", id),
	};
	if uuid::Uuid::parse_str(id).is_err() {
		return Err(invalid("Invalid release ID"));
	}
	audit::target(action, "release", id, "", "");
	audit::key_id(id);
	let snap = store.snapshot(None).await?;
	let generation = snap.generation;
	audit::version(Some(generation));
	if parse_if_match(&headers)? != Some(generation) {
		return Err(conflict("Refresh the current generation"));
	}
	let digest = fleet::baseline(&app.cfg()?.read_to_string().await?)?;
	let (head, active) = fleet::active(&pool, generation)
		.await
		.map_err(|_| conflict("Refresh fleet state"))?;
	let rollback = matches!(change, Change::Rollback { .. });
	let reason = match &change {
		Change::Rollback { reason, .. } | Change::Propose { reason, .. } => {
			if !crate::rbac::valid(reason) {
				return Err(invalid("Provide a reason up to 256 characters"));
			}
			Some(reason)
		},
		_ => None,
	};
	let entries = match &change {
		Change::Propose { entries, .. } => {
			if *entries == active {
				return Err(invalid("Proposal has no changes"));
			}
			entries.clone()
		},
		Change::Rollback { .. } => {
			if head.as_ref() != Some(id) {
				return Err(conflict("Only the current release can be rolled back"));
			}
			let previous:Option<String>=sqlx::query_scalar("SELECT parent.config_json FROM agw_releases current_release LEFT JOIN agw_releases parent ON parent.id=current_release.parent_id WHERE current_release.id=$1").bind(id).fetch_one(&pool).await.map_err(database)?;
			serde_json::from_str(previous.as_deref().unwrap_or("[]")).map_err(anyhow::Error::from)?
		},
		Change::Discard { .. } => vec![],
		_ => {
			let data:Option<String>=sqlx::query_scalar("SELECT config_json FROM agw_releases WHERE id=$1 AND base_generation=$2 AND baseline=$3 AND deployed_generation IS NULL AND NOT discarded").bind(id).bind(generation).bind(&digest).fetch_optional(&pool).await.map_err(database)?;
			serde_json::from_str(&data.ok_or_else(|| conflict("Proposal is stale or unavailable"))?)
				.map_err(anyhow::Error::from)?
		},
	};
	if !matches!(change, Change::Discard { .. }) {
		validate(
			&app,
			fleet,
			&pool,
			&snap.resources,
			&active,
			&entries,
			&digest,
		)
		.await?;
	}
	let publishing = matches!(change, Change::Publish { .. } | Change::Rollback { .. });
	let pending = if publishing {
		Some(PendingWrite::begin(&app).await)
	} else {
		None
	};
	let mut tx = pool.begin().await.map_err(database)?;
	let current: i64 =
		sqlx::query_scalar("SELECT generation FROM agw_config_meta WHERE id=1 FOR UPDATE")
			.fetch_one(&mut *tx)
			.await
			.map_err(database)?;
	if current != generation || fleet::baseline(&app.cfg()?.read_to_string().await?)? != digest {
		return Err(conflict("Configuration changed during review"));
	}
	let release = if rollback { &fresh } else { id };
	if let Some(reason) = reason {
		let data = serde_json::to_string(&entries).map_err(anyhow::Error::from)?;
		sqlx::query("INSERT INTO agw_releases(id,created_ms,base_generation,baseline,parent_id,config_json,author,reason,rollback_of)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)").bind(release).bind(Utc::now().timestamp_millis()).bind(generation).bind(&digest).bind(head).bind(data).bind(actor).bind(reason).bind(rollback.then_some(id))
            .execute(&mut *tx).await.map_err(database)?;
	}
	if matches!(change, Change::Approve { .. } | Change::Discard { .. }) {
		let statement = if matches!(change, Change::Approve { .. }) {
			"UPDATE agw_releases SET approver=$2 WHERE id=$1 AND author<>$2 AND approver IS NULL AND NOT discarded AND deployed_generation IS NULL"
		} else {
			"UPDATE agw_releases SET discarded=true WHERE id=$1 AND author=$2 AND NOT discarded AND deployed_generation IS NULL"
		};
		if sqlx::query(statement)
			.bind(id)
			.bind(actor)
			.execute(&mut *tx)
			.await
			.map_err(database)?
			.rows_affected()
			!= 1
		{
			return Err(denied());
		}
	}
	let mut next = generation;
	if publishing {
		next = config_store::bump_generation_postgres(&mut tx, Some(generation))
			.await
			.map_err(resource_api_error)?;
		if sqlx::query("UPDATE agw_releases SET executor=$2,deployed_generation=$3 WHERE id=$1 AND NOT discarded AND deployed_generation IS NULL AND ((approver IS NOT NULL AND approver<>author) OR rollback_of IS NOT NULL)")
            .bind(release).bind(actor).bind(next).execute(&mut *tx).await.map_err(database)?.rows_affected()!=1{return Err(denied())}
		sqlx::query("UPDATE agw_fleet SET active_id=$1 WHERE id=1")
			.bind(release)
			.execute(&mut *tx)
			.await
			.map_err(database)?;
		config_store::notify_postgres(&mut tx, "fleet").await?;
	}
	tx.commit().await.map_err(database)?;
	if let Some(pending) = pending {
		pending.committed()
	} else {
		audit::persistence("committed")
	}
	audit::version(Some(next));
	audit::key_id(release);
	Ok(Json(json!({"id":release,"generation":next})))
}
