//! Per-organization immutable object delivery and idempotent SIEM forwarding.
//! The queue stores references to finalized events, never a second copy of the payload.
use super::*;
use crate::{apply, schema_de};
use anyhow::{Context, ensure};
use reqwest::{Client, Url};
use sqlx::{PgPool, Postgres, Row, Transaction};
use std::{path::PathBuf, time::Duration};

#[apply(schema_de!)]
pub struct Archive {
	/// Exact issuer-local organizations. An empty name selects unscoped events only.
	pub targets: Vec<Destination>,
	/// Trust anchor for a private object store and SIEM, in PEM format.
	pub ca_file: Option<PathBuf>,
}
#[apply(schema_de!)]
pub struct Destination {
	pub organization: String,
	/// Immutable object store prefix accepting conditional PUT and GET.
	pub objects: String,
	pub object_token_file: PathBuf,
	/// Batch endpoint accepting POST with Idempotency-Key.
	pub siem: String,
	pub siem_token_file: PathBuf,
	/// Minimum local retention. Explicit deletion and successful delivery are also required.
	pub retention_days: u32,
}

fn digest(data: &[u8]) -> String {
	hex::encode(crate::crypto::digest::sha256(data))
}
fn partition(issuer: &str, org: &str) -> String {
	digest(format!("{issuer}\n{org}").as_bytes())
}
impl Destination {
	fn destination(&self) -> String {
		partition(&self.objects, &self.siem)
	}
	fn key(&self, issuer: &str, seq: i64) -> String {
		format!(
			"{}/{}/{seq:020}.json",
			self.objects.trim_end_matches('/'),
			partition(issuer, &self.organization)
		)
	}
}
impl Archive {
	pub(crate) fn validate(&self) -> anyhow::Result<()> {
		let mut names = std::collections::HashSet::new();
		ensure!(!self.targets.is_empty(), "archive targets required");
		for t in &self.targets {
			ensure!(
				(t.organization.is_empty() || crate::rbac::valid(&t.organization))
					&& names.insert(&t.organization)
					&& (1..=36500).contains(&t.retention_days)
					&& t.object_token_file.is_absolute()
					&& t.siem_token_file.is_absolute(),
				"invalid audit archive target"
			);
			for endpoint in [&t.objects, &t.siem] {
				let url = Url::parse(endpoint)?;
				ensure!(
					url.scheme() == "https"
						&& url.username().is_empty()
						&& url.password().is_none()
						&& url.fragment().is_none()
						&& url.query().is_none(),
					"expected HTTPS URL without credentials or parameters"
				);
			}
		}
		Ok(())
	}
	fn client(&self) -> anyhow::Result<Client> {
		let mut b = Client::builder()
			.redirect(reqwest::redirect::Policy::none())
			.timeout(Duration::from_secs(10));
		if let Some(path) = &self.ca_file {
			b = b.tls_certs_merge([reqwest::Certificate::from_pem(&std::fs::read(path)?)?]);
		}
		Ok(b.build()?)
	}
}
type Tx<'a> = Transaction<'a, Postgres>;
async fn lock(tx: &mut Tx<'_>, issuer: &str, t: &Destination) -> anyhow::Result<(bool, i64, i64)> {
	let (dest,held,days,cutoff,revision): (String,bool,i32,i64,i64) = sqlx::query_as(
		"SELECT destination,held,retention_days,(extract(epoch from now()) * 1000)::bigint - retention_days::bigint*86400000,revision FROM agw_archive_scopes WHERE issuer=$1 AND organization=$2 FOR UPDATE",
	)
	.bind(issuer)
	.bind(&t.organization)
	.fetch_one(&mut **tx)
	.await?;
	ensure!(
		dest == t.destination() && days as u32 == t.retention_days,
		"archive destination or retention mismatch"
	);
	Ok((held, cutoff, revision))
}

#[derive(sqlx_macros::FromRow)]
struct Batch {
	sequence: i64,
	digest: String,
	previous: String,
	count: i32,
	archived: bool,
	failures: i32,
}
fn envelope(
	issuer: &str,
	org: &str,
	sequence: i64,
	previous: &str,
	rows: &[serde_json::Value],
) -> anyhow::Result<Vec<u8>> {
	let manifest = serde_json::json!({"version":1,"issuer":issuer,"organization":org,"sequence":sequence,"previous":previous,
        "count":rows.len(),"eventsSha256":digest(&serde_json::to_vec(rows)?)});
	Ok(serde_json::to_vec(
		&serde_json::json!({"manifest":manifest,"events":rows}),
	)?)
}

async fn payload(tx: &mut Tx<'_>, issuer: &str, org: &str, b: &Batch) -> anyhow::Result<Vec<u8>> {
	let events=sqlx::query_as::<_,audit::Entry>("SELECT a.* FROM agw_audit a JOIN agw_archive_entries e ON a.id=e.event
        WHERE e.issuer=$1 AND e.organization=$2 AND e.sequence=$3 AND a.issuer=e.issuer AND a.organization=e.organization AND a.status<>0 ORDER BY a.occurred_ms,a.id FOR UPDATE OF a")
        .bind(issuer).bind(org).bind(b.sequence).fetch_all(&mut **tx).await?;
	ensure!(
		events.len() == b.count as usize,
		"archive event count mismatch"
	);
	let data = encode(issuer, org, b.sequence, &b.previous, &events)?;
	ensure!(digest(&data) == b.digest, "archive checksum mismatch");
	Ok(data)
}
fn encode(
	issuer: &str,
	org: &str,
	seq: i64,
	prev: &str,
	events: &[audit::Entry],
) -> anyhow::Result<Vec<u8>> {
	let rows = events
		.iter()
		.map(serde_json::to_value)
		.collect::<Result<Vec<_>, _>>()?;
	envelope(issuer, org, seq, prev, &rows)
}

async fn prepare(pool: &PgPool, issuer: &str, t: &Destination) -> anyhow::Result<()> {
	let mut tx = pool.begin().await?;
	let org = &t.organization;
	lock(&mut tx, issuer, t).await?;
	let latest:Option<(i64,String,bool)>=sqlx::query_as("SELECT sequence,digest,delivered FROM agw_archive_batches WHERE issuer=$1 AND organization=$2 ORDER BY sequence DESC LIMIT 1")
        .bind(issuer).bind(org).fetch_optional(&mut *tx).await?;
	let (seq, prev, done) = latest.unwrap_or((0, String::new(), true));
	if !done {
		return Ok(());
	}
	let events=sqlx::query_as::<_,audit::Entry>("SELECT a.* FROM agw_audit a WHERE issuer=$1 AND organization=$2 AND status<>0 AND NOT EXISTS (SELECT FROM agw_archive_entries e WHERE e.event=a.id) ORDER BY occurred_ms,id LIMIT 200 FOR UPDATE")
        .bind(issuer).bind(org).fetch_all(&mut *tx).await?;
	let Some(last) = events.last() else {
		return Ok(());
	};
	let seq = seq + 1;
	let hash = digest(&encode(issuer, org, seq, &prev, &events)?);
	sqlx::query("INSERT INTO agw_archive_batches(issuer,organization,sequence,digest,previous,count,last_ms) VALUES ($1,$2,$3,$4,$5,$6,$7)")
        .bind(issuer).bind(org).bind(seq).bind(hash).bind(prev).bind(events.len() as i32).bind(last.occurred_ms).execute(&mut *tx).await?;
	sqlx::query("INSERT INTO agw_archive_entries(issuer,organization,sequence,event) SELECT $1,$2,$3,unnest($4::text[])")
        .bind(issuer).bind(org).bind(seq).bind(events.iter().map(|e|e.id.as_str()).collect::<Vec<_>>()).execute(&mut *tx).await?;
	tx.commit().await?;
	Ok(())
}

async fn token(path: &PathBuf) -> anyhow::Result<String> {
	let token = tokio::fs::read_to_string(path).await?;
	ensure!(!token.trim().is_empty(), "missing delivery credential");
	Ok(token.trim().into())
}
async fn verify(client: &Client, t: &Destination, url: &str, data: &[u8]) -> anyhow::Result<()> {
	let mut r = client
		.get(url)
		.bearer_auth(token(&t.object_token_file).await?)
		.send()
		.await?;
	ensure!(r.status() == StatusCode::OK, "archive read failed");
	let mut remaining = data;
	while let Some(chunk) = r.chunk().await? {
		remaining = remaining
			.strip_prefix(chunk.as_ref())
			.context("archive object mismatch")?;
	}
	ensure!(remaining.is_empty(), "truncated archive object");
	Ok(())
}
async fn send(
	client: &Client,
	t: &Destination,
	issuer: &str,
	b: &Batch,
	data: Vec<u8>,
) -> anyhow::Result<()> {
	let url = t.key(issuer, b.sequence);
	if b.archived {
		let response = client
			.post(&t.siem)
			.bearer_auth(token(&t.siem_token_file).await?)
			.header("content-type", "application/json")
			.header("idempotency-key", &b.digest)
			.body(data)
			.send()
			.await?;
		ensure!(response.status().is_success(), "SIEM delivery failed");
	} else {
		let response = client
			.put(&url)
			.bearer_auth(token(&t.object_token_file).await?)
			.header("content-type", "application/json")
			.header("if-none-match", "*")
			.body(data.clone())
			.send()
			.await?;
		ensure!(
			response.status().is_success() || response.status() == StatusCode::PRECONDITION_FAILED,
			"object write failed"
		);
		verify(client, t, &url, &data).await?;
	}
	Ok(())
}

async fn tick(pool: &PgPool, client: &Client, issuer: &str, t: &Destination) -> anyhow::Result<()> {
	prepare(pool, issuer, t).await?;
	let mut tx = pool.begin().await?;
	let org = &t.organization;
	let Some(b)=sqlx::query_as::<_,Batch>("SELECT * FROM agw_archive_batches WHERE issuer=$1 AND organization=$2 AND NOT delivered AND retry_at<=now() FOR UPDATE SKIP LOCKED")
        .bind(issuer).bind(org).fetch_optional(&mut *tx).await? else {return Ok(())};
	let delivered = match payload(&mut tx, issuer, org, &b).await {
		Ok(data) => send(client, t, issuer, &b, data).await.is_ok(),
		Err(_) => false,
	};
	let failures = if delivered {
		0
	} else {
		b.failures.saturating_add(1)
	};
	if !delivered {
		tracing::error!(partition=%partition(issuer,org),sequence=b.sequence,failures,archived=b.archived,"audit delivery failed; evidence retained");
	}
	sqlx::query("UPDATE agw_archive_batches SET archived=archived OR $4,delivered=archived AND $4,failures=$5,retry_at=clock_timestamp()+make_interval(secs=>$6) WHERE issuer=$1 AND organization=$2 AND sequence=$3")
        .bind(issuer).bind(org).bind(b.sequence).bind(delivered).bind(failures)
        .bind(if delivered {0.0} else {2f64.powi(failures.min(8))}).execute(&mut *tx).await?;
	tx.commit().await?;
	Ok(())
}

pub(crate) async fn start(
	config: &crate::Config,
	store: &crate::config_store::ConfigResourceStore,
) -> anyhow::Result<()> {
	let Some(archive) = &config.audit_archive else {
		return Ok(());
	};
	let crate::database::DatabasePool::Postgres(pool) = store.pool() else {
		anyhow::bail!("archive requires PostgreSQL")
	};
	let issuer = config
		.rbac
		.as_ref()
		.context("archive requires RBAC")?
		.issuer
		.clone();
	let client = archive.client()?;
	for t in &archive.targets {
		sqlx::query("INSERT INTO agw_archive_scopes(issuer,organization,destination,retention_days) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING")
            .bind(&issuer).bind(&t.organization).bind(t.destination()).bind(t.retention_days as i32).execute(&pool).await?;
		let mut tx = pool.begin().await?;
		lock(&mut tx, &issuer, t).await?;
		tx.commit().await?;
	}
	let weak = Arc::downgrade(archive);
	tokio::spawn(async move {
		loop {
			tokio::time::sleep(Duration::from_secs(1)).await;
			let Some(archive) = weak.upgrade() else { break };
			for t in &archive.targets {
				if tick(&pool, &client, &issuer, t).await.is_err() {
					tracing::error!(partition=%partition(&issuer,&t.organization),"audit archive queue unavailable");
				}
			}
		}
	});
	Ok(())
}

fn forbidden() -> ErrorResponse {
	ErrorResponse::Status(StatusCode::FORBIDDEN, "Archive access denied".into())
}
fn unavailable<E>(_: E) -> ErrorResponse {
	ErrorResponse::Status(
		StatusCode::SERVICE_UNAVAILABLE,
		"Archive verification or storage unavailable".into(),
	)
}
fn settings(app: &App) -> Result<(&Archive, &str, PgPool), ErrorResponse> {
	let archive = app.state.audit_archive.as_deref().ok_or_else(forbidden)?;
	let issuer = &app.state.rbac.as_ref().ok_or_else(forbidden)?.issuer;
	let crate::database::DatabasePool::Postgres(pool) = app.config_resource_store()?.pool() else {
		return Err(forbidden());
	};
	Ok((archive, issuer, pool))
}
pub(super) async fn status(
	State(app): State<App>,
	who: Option<Extension<access::Principal>>,
) -> Result<impl IntoResponse, ErrorResponse> {
	let Extension(who) = who.ok_or_else(forbidden)?;
	if !who.audit {
		return Err(forbidden());
	}
	let (archive, issuer, pool) = settings(&app)?;
	let mut results = Vec::new();
	for t in &archive.targets {
		let r = sqlx::query(
			"SELECT held,revision,retention_days,coalesce(max(sequence) FILTER(WHERE archived),0) head,coalesce(max(failures),0) failures,
            count(*) FILTER(WHERE NOT delivered) pending,
            (array_agg(digest ORDER BY sequence) FILTER(WHERE delivered AND purged_at IS NULL AND last_ms<(extract(epoch from now())*1000)::bigint-retention_days::bigint*86400000))[1] candidate,
            count(*) FILTER(WHERE delivered AND purged_at IS NULL AND last_ms<(extract(epoch from now())*1000)::bigint-retention_days::bigint*86400000) expired,
            (array_agg(digest ORDER BY sequence DESC) FILTER(WHERE archived))[1] digest
            FROM agw_archive_scopes s LEFT JOIN agw_archive_batches b USING(issuer,organization)
            WHERE issuer=$1 AND organization=$2 GROUP BY held,revision,retention_days",
		)
		.bind(issuer)
		.bind(&t.organization)
		.fetch_one(&pool)
		.await
		.map_err(unavailable)?;
		results.push(serde_json::json!({"organization":t.organization,"revision":r.get::<i64,_>("revision"),"held":r.get::<bool,_>("held"),"head":r.get::<i64,_>("head"),
            "digest":r.get::<Option<String>,_>("digest"),"candidate":r.get::<Option<String>,_>("candidate"),"pending":r.get::<i64,_>("pending"),"failures":r.get::<i32,_>("failures"),
            "retentionDays":r.get::<i32,_>("retention_days"),"expired":r.get::<i64,_>("expired")}));
	}
	Ok(([("cache-control", "no-store")], Json(results)))
}
#[derive(serde::Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct Action {
	organization: String,
	action: String,
	candidate: Option<String>,
	revision: i64,
}
pub(super) async fn manage(
	State(app): State<App>,
	who: Option<Extension<access::Principal>>,
	headers: HeaderMap,
	Json(action): Json<Action>,
) -> Result<impl IntoResponse, ErrorResponse> {
	let Extension(who) = who.ok_or_else(forbidden)?;
	access::check_subject(&who, &headers)?;
	app.ensure_writable()?;
	let (archive, issuer, pool) = settings(&app)?;
	let org = &action.organization;
	let purge = action.action == "purge";
	if who.subject.is_none()
		|| !(if purge {
			who.audit_delete
		} else {
			who.platform_admin && matches!(action.action.as_str(), "hold" | "release")
		}) {
		return Err(forbidden());
	}
	let t = archive
		.targets
		.iter()
		.find(|t| &t.organization == org)
		.ok_or_else(forbidden)?;
	audit::target(&action.action, "archive", "", org, "");
	let mut tx = pool.begin().await.map_err(unavailable)?;
	let (held, cutoff, revision) = lock(&mut tx, issuer, t).await.map_err(unavailable)?;
	if revision != action.revision || (!purge && held == (action.action == "hold")) {
		return Err(ErrorResponse::Status(
			StatusCode::CONFLICT,
			"Archive settings changed. Refresh and confirm again.".into(),
		));
	}
	let mut removed = 0;
	if purge {
		if held {
			return Err(ErrorResponse::Status(
				StatusCode::CONFLICT,
				"Legal hold is active".into(),
			));
		}
		let b=sqlx::query_as::<_,Batch>("SELECT * FROM agw_archive_batches WHERE issuer=$1 AND organization=$2 AND delivered AND purged_at IS NULL AND last_ms<$3 ORDER BY sequence LIMIT 1 FOR UPDATE")
            .bind(issuer).bind(org).bind(cutoff).fetch_optional(&mut *tx).await.map_err(unavailable)?;
		let Some(b) = b.filter(|b| Some(&b.digest) == action.candidate.as_ref()) else {
			return Err(ErrorResponse::Status(
				StatusCode::CONFLICT,
				"Refresh the expired batch before deletion".into(),
			));
		};
		{
			let bytes = payload(&mut tx, issuer, org, &b)
				.await
				.map_err(unavailable)?;
			verify(
				&archive.client().map_err(unavailable)?,
				t,
				&t.key(issuer, b.sequence),
				&bytes,
			)
			.await
			.map_err(unavailable)?;
			removed=sqlx::query("DELETE FROM agw_audit a USING agw_archive_entries e WHERE a.id=e.event AND a.issuer=$1 AND a.organization=$2 AND e.issuer=$1 AND e.organization=$2 AND e.sequence=$3 AND a.occurred_ms<$4")
                .bind(issuer).bind(org).bind(b.sequence).bind(cutoff).execute(&mut *tx).await.map_err(unavailable)?.rows_affected();
			if removed != b.count as u64 {
				return Err(unavailable(()));
			}
			sqlx::query("UPDATE agw_archive_batches SET purged_at=now() WHERE issuer=$1 AND organization=$2 AND sequence=$3")
                .bind(issuer).bind(org).bind(b.sequence).execute(&mut *tx).await.map_err(unavailable)?;
			audit::summary(format!("purged batch {} ({} events)", b.sequence, removed));
		}
	} else {
		sqlx::query(
			"UPDATE agw_archive_scopes SET held=$3,revision=revision+1 WHERE issuer=$1 AND organization=$2",
		)
		.bind(issuer)
		.bind(org)
		.bind(action.action == "hold")
		.execute(&mut *tx)
		.await
		.map_err(unavailable)?;
	}
	tx.commit().await.map_err(unavailable)?;
	audit::persistence("committed");
	Ok(Json(serde_json::json!({"removed":removed})))
}
