//! Usage accounting is independent of diagnostic log sampling and payload
//! capture. Only the fields in Event and Attempt can enter the durable spool.
use crate::{apply, cel::LLMContext, http::apikey::TenantScope, proxy::ProxyError, schema_de};
use anyhow::{Context, ensure};
use chrono::Utc;
use rust_decimal::{Decimal, prelude::ToPrimitive};
use serde::{Deserialize, Serialize};
use sqlx::PgPool;
use std::{
	path::{Path, PathBuf},
	sync::{Arc, OnceLock},
	time::Duration,
};
use tokio::{fs, io::AsyncWriteExt, sync::mpsc};

mod attribution;
mod budget;
pub(crate) use budget::TeamBudget;

#[apply(schema_de!)]
pub struct Settings {
	/// Private, persistent, per-replica directory for replay after PostgreSQL outages.
	pub outbox: PathBuf,
	/// Stable name in the ledger. In Fleet mode this is the configured gateway.
	#[serde(default)]
	pub gateway: Option<String>,
	/// Version of the deployed price catalog, saved with each charge.
	pub price_version: String,
	/// Workspace allocation rules and verified JWT membership for MCP traffic.
	#[serde(default)]
	pub cost_centers: Vec<Center>,
	/// Additional shared calendar-month limits. Per-key budgets are unchanged.
	#[serde(default)]
	pub budgets: Vec<TeamBudget>,
}

#[apply(schema_de!)]
pub struct Center {
	pub organization: String,
	pub workspace: String,
	pub name: String,
	/// Signed MCP subjects that map to exactly this workspace.
	#[serde(default)]
	pub mcp_users: Vec<String>,
	/// Internal allocation per USD of supplier cost. 10000 means pass-through.
	#[serde(default = "pass_through")]
	pub allocation_bps: u32,
}
fn pass_through() -> u32 {
	10000
}

#[derive(Debug)]
pub struct Meter {
	config: Settings,
	gateway: String,
	issuer: String,
	handle: OnceLock<Handle>,
}

#[derive(Debug)]
enum Write {
	Usage(Event),
	Flush(tokio::sync::oneshot::Sender<()>),
}

#[derive(Debug)]
struct Handle {
	lookup: Option<attribution::Lookup>,
	pool: PgPool,
	tx: mpsc::Sender<Write>,
}

#[derive(Debug)]
pub(crate) struct Capture {
	slot: mpsc::OwnedPermit<Write>,
	event: Event,
	mcp: bool,
	pub(crate) catalog: String,
	_lease: Option<tokio_util::sync::DropGuard>,
}

#[derive(Debug, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Event {
	version: u8,
	id: String,
	gateway: String,
	started_ms: i64,
	completed_ms: i64,
	scope: Option<TenantScope>,
	#[serde(default, skip_serializing_if = "Option::is_none")]
	attribution: Option<Box<attribution::Attribution>>,
	cost_center: String,
	allocation_bps: u32,
	price_version: String,
	attempts: Vec<Attempt>,
}

#[derive(Debug, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Attempt {
	catalog: String,
	attempt: u32,
	kind: String,
	model: String,
	provider: String,
	status: Option<u16>,
	streaming: bool,
	interrupted: bool,
	cached_tokens: Option<u64>,
	input: Option<u64>,
	output: Option<u64>,
	tokens: Option<i64>,
	nanos: Option<i64>,
}

fn nanos(amount: Decimal) -> Option<i64> {
	amount
		.checked_mul(Decimal::from(1_000_000_000))?
		.round()
		.to_i64()
}

// Some providers deserialize an empty usage object to all zero counters.
// Treat the ambiguous all-zero case as unknown. A nonzero monetary charge
// is independent evidence (e.g. page- or duration-priced requests).
fn measured_cost(cost: Option<Decimal>, tokens: Option<i64>) -> Option<i64> {
	nanos(cost.filter(|v| !v.is_zero() || tokens.is_some_and(|v| v > 0))?)
}

impl Meter {
	pub(crate) fn new(
		config: Settings,
		issuer: String,
		fleet: Option<&crate::fleet::Fleet>,
	) -> anyhow::Result<Self> {
		let gateway = fleet
			.map(|f| f.gateway.clone())
			.or_else(|| config.gateway.clone())
			.context("config.metering requires a gateway name")?;
		let valid = crate::rbac::valid;
		ensure!(
			valid(&gateway) && valid(&config.price_version) && config.outbox.is_absolute(),
			"invalid metering gateway, price version or outbox"
		);
		let mut centers = std::collections::HashSet::new();
		let mut users = std::collections::HashSet::new();
		for c in &config.cost_centers {
			ensure!(
				valid(&c.name)
					&& valid(&c.organization)
					&& valid(&c.workspace)
					&& centers.insert((&c.organization, &c.workspace))
					&& c.mcp_users.iter().all(|u| valid(u) && users.insert(u)),
				"invalid or ambiguous cost center or MCP user"
			);
		}
		budget::validate(&config.budgets)?;
		Ok(Self {
			config,
			issuer,
			gateway,
			handle: OnceLock::new(),
		})
	}

	pub(crate) async fn start(
		self: &Arc<Self>,
		store: &crate::config_store::ConfigResourceStore,
	) -> anyhow::Result<()> {
		let crate::database::DatabasePool::Postgres(pool) = store.pool() else {
			anyhow::bail!("metering requires PostgreSQL")
		};
		self.start_writer(pool, None).await
	}

	/// The Gateway API controller owns configuration. Initialize only the
	/// ledger migration in an independent runtime database, never Fleet/IAM.
	pub async fn start_xds(
		self: &Arc<Self>,
		db: crate::database::DatabasePool,
	) -> anyhow::Result<()> {
		let crate::database::DatabasePool::Postgres(pool) = db else {
			anyhow::bail!("xDS metering requires PostgreSQL")
		};
		ensure!(self.issuer.is_empty(), "expected xDS metering mode");
		let mut migrations = sqlx_macros::migrate!("./src/config_store/fleet_migrations");
		migrations
			.migrations
			.to_mut()
			.retain(|m| matches!(m.version, 2 | 3));
		migrations.dangerous_set_table_name("_agentgateway_xds_usage_migrations");
		migrations.run(&pool).await?;
		let mut snapshots = sqlx_macros::migrate!("./src/metering/xds_migrations");
		snapshots.dangerous_set_table_name("_agentgateway_xds_attribution_migrations");
		snapshots.run(&pool).await?;
		let lookup = attribution::Lookup::open()?;
		self.start_writer(pool, lookup).await
	}

	async fn start_writer(
		self: &Arc<Self>,
		pool: PgPool,
		lookup: Option<attribution::Lookup>,
	) -> anyhow::Result<()> {
		let path = self.config.outbox.clone();
		fs::create_dir_all(&path).await?;
		let probe = path.join(format!(".check-{}", uuid::Uuid::new_v4()));
		fs::File::create_new(&probe).await?;
		fs::remove_file(probe).await?;
		budget::initialize(&pool, &self.config.budgets).await?;
		let (tx, mut rx) = mpsc::channel::<Write>(4096);
		self
			.handle
			.set(Handle {
				lookup,
				pool: pool.clone(),
				tx,
			})
			.map_err(|_| anyhow::anyhow!("meter already running"))?;
		let writer = path.clone();
		tokio::spawn(async move {
			while let Some(message) = rx.recv().await {
				let event = match message {
					Write::Usage(event) => event,
					Write::Flush(done) => {
						let _ = done.send(());
						continue;
					},
				};
				while let Err(e) = persist(&writer, &event).await {
					tracing::error!(error=%e,"usage spool unavailable, retrying");
					tokio::time::sleep(Duration::from_secs(1)).await;
				}
			}
		});
		let weak = Arc::downgrade(self);
		tokio::spawn(async move {
			let mut delay = 1;
			while weak.strong_count() > 0 {
				match drain(&pool, &path).await {
					Ok(()) => delay = 1,
					Err(err) => {
						tracing::warn!(error=%err,"usage delivery failed, retaining local events");
						delay = (delay * 2).min(30);
					},
				}
				tokio::time::sleep(Duration::from_millis(250 * delay)).await;
			}
		});
		Ok(())
	}

	pub(crate) async fn flush(&self) -> anyhow::Result<()> {
		let Some(handle) = self.handle.get() else {
			return Ok(());
		};
		let (tx, rx) = tokio::sync::oneshot::channel();
		tokio::time::timeout(Duration::from_secs(30), async {
			handle
				.tx
				.send(Write::Flush(tx))
				.await
				.map_err(|_| anyhow::anyhow!("meter writer stopped"))?;
			rx.await?;
			Ok(())
		})
		.await
		.context("meter flush timed out")?
	}

	pub(crate) async fn begin_ai(
		&self,
		req: &::http::Extensions,
		route: Option<&crate::types::agent::RouteName>,
		uid: Option<&str>,
	) -> Result<Capture, ProxyError> {
		let mut capture = self.capture(req, false)?;
		let native;
		let rules = if self.issuer.is_empty() {
			let assignment = req
				.get::<crate::http::apikey::Claims>()
				.map(|c| &c.metadata);
			// Only a verified controller-owned key matching the selected route can
			// select a namespace. Ignore arbitrary tenant metadata on other keys.
			capture.event.scope = None;
			if let Some(meta) = assignment.filter(|m| m.get("agwNative").is_some()) {
				let (scope, rule) =
					assignment_for_route(meta, route.ok_or(ProxyError::AuthorizationFailed)?)?;
				capture.event.cost_center = scope.workspace.clone();
				capture.event.scope = Some(scope);
				native = rule;
				native.as_slice()
			} else {
				&[][..]
			}
		} else {
			self.config.budgets.as_slice()
		};
		let handle = self.handle.get().ok_or(ProxyError::MeteringUnavailable)?;
		if !rules.is_empty() {
			capture._lease = budget::reserve(&handle.pool, &capture.event, rules).await?;
		}
		if let Some(lookup) = &handle.lookup {
			lookup.apply(&mut capture.event, route, uid).await;
		}
		Ok(capture)
	}

	pub(crate) fn capture(&self, req: &::http::Extensions, mcp: bool) -> Result<Capture, ProxyError> {
		let handle = self.handle.get().ok_or(ProxyError::MeteringUnavailable)?;
		let slot = handle
			.tx
			.clone()
			.try_reserve_owned()
			.map_err(|_| ProxyError::MeteringUnavailable)?;
		// MCP mappings only accept the configured issuer. Never infer a
		// workspace from a request header, a model name or editable log fields.
		let scope: Option<TenantScope> = if mcp {
			req.get::<crate::http::jwt::Claims>().and_then(|c| {
				if c.inner.get("iss")?.as_str()? != self.issuer {
					return None;
				}
				let sub = c.inner.get("sub")?.as_str()?;
				let center = self
					.config
					.cost_centers
					.iter()
					.find(|c| c.mcp_users.iter().any(|u| u == sub))?;
				Some(TenantScope {
					organization: center.organization.clone(),
					workspace: center.workspace.clone(),
					user: sub.into(),
				})
			})
		} else {
			req
				.get::<crate::http::apikey::Claims>()
				.and_then(|c| serde_json::from_value(c.metadata.get("tenant")?.clone()).ok())
		};
		let center = scope.as_ref().and_then(|s| {
			self
				.config
				.cost_centers
				.iter()
				.find(|c| c.organization == s.organization && c.workspace == s.workspace)
		});
		let event = Event {
			version: 1,
			id: uuid::Uuid::now_v7().to_string(),
			gateway: self.gateway.clone(),
			started_ms: Utc::now().timestamp_millis(),
			completed_ms: 0,
			cost_center: center
				.map(|c| c.name.clone())
				.unwrap_or_else(|| "unallocated".into()),
			allocation_bps: center.map(|c| c.allocation_bps).unwrap_or(10000),
			price_version: self.config.price_version.clone(),
			scope,
			attribution: None,
			attempts: Vec::new(),
		};
		Ok(Capture {
			slot,
			event,
			mcp,
			catalog: String::new(),
			_lease: None,
		})
	}
}

fn assignment_for_route(
	meta: &serde_json::Value,
	route: &crate::types::agent::RouteName,
) -> Result<(TenantScope, Option<TeamBudget>), ProxyError> {
	let spec = &meta["agwNative"];
	let Some(user) = spec
		.get("user")
		.unwrap_or(&meta["virtualKey"])
		.as_str()
		.filter(|s| crate::rbac::valid(s))
	else {
		return Err(ProxyError::AuthorizationFailed);
	};
	if !crate::rbac::valid(&route.namespace)
		|| !crate::rbac::valid(&route.name)
		|| spec["namespace"].as_str() != Some(route.namespace.as_str())
		|| spec["route"].as_str() != Some(route.name.as_str())
	{
		return Err(ProxyError::AuthorizationFailed);
	}
	let scope = TenantScope {
		organization: route.namespace.to_string(),
		workspace: route.name.to_string(),
		user: user.into(),
	};
	let rule = if let Some(raw) = spec.get("budget") {
		let mut raw = raw.clone();
		let obj = raw.as_object_mut().ok_or(ProxyError::AuthorizationFailed)?;
		let mut subject = serde_json::json!({"organization":scope.organization});
		if spec.get("user").is_some() {
			subject["user"] = scope.user.clone().into();
		}
		obj.insert("subject".into(), subject);
		let budget: TeamBudget =
			serde_json::from_value(raw).map_err(|_| ProxyError::AuthorizationFailed)?;
		budget::validate(std::slice::from_ref(&budget)).map_err(|_| ProxyError::AuthorizationFailed)?;
		Some(budget)
	} else {
		None
	};
	Ok((scope, rule))
}

impl Capture {
	pub(crate) fn audit(&self) -> Option<(String, &'static str)> {
		(!self.event.attempts.is_empty()).then(|| {
			(
				self.event.id.clone(),
				if self.event.scope.is_some() {
					"resolved"
				} else {
					"unresolved"
				},
			)
		})
	}

	pub(crate) fn attempt(
		&mut self,
		attempt: u8,
		status: Option<crate::http::StatusCode>,
		llm: Option<&LLMContext>,
		request: Option<&crate::llm::LLMRequest>,
		mcp: Option<&crate::mcp::MCPInfo>,
		interrupted: bool,
	) {
		let id = u32::from(attempt);
		// Backoff may time out or a capped request may be unreplayable.
		if self.event.attempts.last().is_some_and(|a| a.attempt == id) {
			return;
		}
		let status = status.map(|s| s.as_u16());
		if self.mcp {
			let Some(m) = mcp.filter(|m| m.dispatched && m.method_name.as_deref() == Some("tools/call"))
			else {
				return;
			};
			self.event.attempts.push(Attempt {
				catalog: String::new(),
				attempt: id,
				kind: "mcp".into(),
				model: m.resource_name().unwrap_or("unknown").into(),
				provider: m.target_name().unwrap_or("unknown").to_string(),
				status,
				streaming: false,
				interrupted,
				cached_tokens: None,
				input: None,
				output: None,
				tokens: None,
				nanos: None,
			});
			return;
		}
		if llm.is_none() && request.is_none() {
			return;
		}
		let tokens = llm
			.and_then(|l| {
				l.total_tokens
					.or_else(|| l.input_tokens?.checked_add(l.output_tokens?))
			})
			.and_then(|t| i64::try_from(t).ok())
			.filter(|t| *t > 0);
		self.event.attempts.push(Attempt {
			attempt: id,
			catalog: self.catalog.clone(),
			kind: "llm".into(),
			model: llm
				.map(|l| l.request_model.to_string())
				.or_else(|| request.map(|r| r.request_model.to_string()))
				.unwrap_or_default(),
			provider: llm
				.map(|l| l.provider.to_string())
				.or_else(|| request.map(|r| r.provider.to_string()))
				.unwrap_or_default(),
			status,
			streaming: llm.is_some_and(|l| l.streaming) || request.is_some_and(|r| r.streaming),
			interrupted,
			cached_tokens: llm.and_then(|l| l.cached_input_tokens),
			input: llm.and_then(|l| l.input_tokens),
			output: llm.and_then(|l| l.output_tokens),
			tokens,
			nanos: measured_cost(llm.and_then(|l| Some(l.cost.as_ref()?.total())), tokens),
		});
	}
	pub(crate) fn finish(mut self) {
		// Empty LLM attempts (discovery or pre-routing errors) release holds.
		if !self.mcp || !self.event.attempts.is_empty() {
			self.event.completed_ms = Utc::now().timestamp_millis();
			self.slot.send(Write::Usage(self.event));
		}
	}
}

async fn persist(dir: &Path, e: &Event) -> anyhow::Result<()> {
	let tmp = dir.join(format!("{}.tmp", e.id));
	let mut file = fs::File::create(&tmp).await?;
	file.write_all(&serde_json::to_vec(e)?).await?;
	file.sync_all().await?;
	drop(file);
	fs::rename(tmp, dir.join(format!("{}.usage", e.id))).await?;
	#[cfg(unix)]
	fs::File::open(dir).await?.sync_all().await?;
	Ok(())
}

async fn drain(pool: &PgPool, dir: &Path) -> anyhow::Result<()> {
	// Amortize commits under load without holding two organizations' locks.
	let mut batch: Vec<(Event, PathBuf)> = Vec::new();
	let mut files = fs::read_dir(dir).await?;
	while let Some(file) = files.next_entry().await? {
		let path = file.path();
		if path.extension().and_then(|s| s.to_str()) != Some("usage")
			|| !file.file_type().await?.is_file()
		{
			continue;
		}
		let event: Event = match serde_json::from_slice::<Event>(&fs::read(&path).await?) {
			Ok(e) if e.version == 1 && path.file_stem().and_then(|s| s.to_str()) == Some(&e.id) => e,
			_ => {
				tracing::error!("unrecognized usage event, retaining for review");
				continue;
			},
		};
		if batch.len() == 16
			|| batch
				.first()
				.is_some_and(|(first, _)| first.organization() != event.organization())
		{
			deliver_batch(pool, &mut batch).await?;
		}
		batch.push((event, path));
	}
	if !batch.is_empty() {
		deliver_batch(pool, &mut batch).await?;
	}
	budget::cleanup(pool).await
}

impl Event {
	fn organization(&self) -> &str {
		self.scope.as_ref().map_or("", |s| s.organization.as_str())
	}
}

async fn deliver_batch(pool: &PgPool, batch: &mut Vec<(Event, PathBuf)>) -> anyhow::Result<()> {
	let mut tx = pool.begin().await?;
	lock_period(&mut tx, batch[0].0.organization()).await?;
	for (event, _) in batch.iter() {
		deliver(&mut tx, event).await?;
	}
	tx.commit().await?;
	// A failed commit leaves every file available for idempotent replay.
	for (_, path) in batch.drain(..) {
		fs::remove_file(path).await?;
	}
	Ok(())
}

// A month close and an arriving event take the same per-organization lock.
// A late event is always posted to the first open period, never silently
// folded into a statement a finance team has already downloaded.
pub(crate) async fn lock_period(
	tx: &mut sqlx::Transaction<'_, sqlx::Postgres>,
	org: &str,
) -> anyhow::Result<()> {
	sqlx::query("SELECT pg_advisory_xact_lock(hashtextextended($1,17))")
		.bind(org)
		.execute(&mut **tx)
		.await?;
	Ok(())
}

async fn deliver(
	tx: &mut sqlx::Transaction<'_, sqlx::Postgres>,
	event: &Event,
) -> anyhow::Result<()> {
	if !event.attempts.is_empty() {
		let (org, ws, principal) = event
			.scope
			.as_ref()
			.map(|s| {
				(
					s.organization.as_str(),
					s.workspace.as_str(),
					s.user.as_str(),
				)
			})
			.unwrap_or_default();

		let inserted=sqlx::query("INSERT INTO agw_usage_events(id,version,gateway,organization,workspace,principal,cost_center,price_version,allocation_bps,started_ms,completed_ms)
            VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT(id) DO NOTHING")
            .bind(&event.id).bind(i32::from(event.version)).bind(&event.gateway).bind(org).bind(ws).bind(principal)
            .bind(&event.cost_center).bind(&event.price_version).bind(i64::from(event.allocation_bps)).bind(event.started_ms).bind(event.completed_ms).execute(&mut **tx).await?;
		if inserted.rows_affected() == 0 {
			return Ok(());
		}
		if let Some(snapshot) = &event.attribution {
			sqlx::query("INSERT INTO agw_usage_attributions(event_id,snapshot) VALUES ($1,$2)")
				.bind(&event.id)
				.bind(sqlx::types::Json(snapshot))
				.execute(&mut **tx)
				.await?;
		}
		let service = chrono::DateTime::from_timestamp_millis(event.started_ms)
			.context("invalid event date")?
			.format("%Y-%m")
			.to_string();
		let period: String = sqlx::query_scalar(
			"WITH RECURSIVE months(period) AS (
              SELECT $1::text UNION ALL
              SELECT to_char(to_date(m.period,'YYYY-MM')+interval '1 month','YYYY-MM')
              FROM months m JOIN agw_statements s ON s.organization=$2 AND s.period=m.period
            ) SELECT max(period) FROM months",
		)
		.bind(&service)
		.bind(org)
		.fetch_one(&mut **tx)
		.await?;
		for a in &event.attempts {
			let allocated = a.nanos.and_then(|n| {
				i64::try_from((i128::from(n) * i128::from(event.allocation_bps) + 5000) / 10000).ok()
			});
			sqlx::query("INSERT INTO agw_charges(event_id,attempt,kind,provider,model,status,streaming,interrupted,input_tokens,cached_tokens,output_tokens,tokens,supplier_nanos,allocation_nanos,service_month,book_month,catalog)
                VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)")
                .bind(&event.id).bind(i32::try_from(a.attempt)?).bind(&a.kind).bind(&a.provider).bind(&a.model)
                .bind(a.status.map(i32::from)).bind(a.streaming).bind(a.interrupted)
                .bind(a.input.and_then(|n|n.to_i64())).bind(a.cached_tokens.and_then(|n|n.to_i64())).bind(a.output.and_then(|n|n.to_i64()))
                .bind(a.tokens).bind(a.nanos).bind(allocated).bind(&service).bind(&period).bind(&a.catalog)
                .execute(&mut **tx).await?;
		}
	}
	budget::settle(tx, event).await
}

#[cfg(test)]
mod tests {
	use super::*;
	#[test]
	fn namespace_bound_native_budget() {
		let route = crate::types::agent::RouteName {
			name: "chat".into(),
			namespace: "red".into(),
			rule_name: None,
			kind: None,
		};
		let mut meta = serde_json::json!({"virtualKey":"alice","agwNative":{"namespace":"red","route":"chat","budget":{"name":"shared","limit":{"unit":"Tokens","amount":120.0},"reserve":20.0,"timeZone":"UTC","onBudgetExceeded":"Block"}}});
		let (scope, b) = assignment_for_route(&meta, &route).unwrap();
		assert_eq!(scope.user, "alice");
		assert_eq!(b.unwrap().subject.organization, "red");
		meta["agwNative"]["user"] = "staff".into();
		let (scope, b) = assignment_for_route(&meta, &route).unwrap();
		assert_eq!(scope.user, "staff");
		assert_eq!(b.unwrap().subject.user.as_deref(), Some("staff"));
		meta["agwNative"]["namespace"] = "blue".into();
		assert!(assignment_for_route(&meta, &route).is_err());
	}

	#[test]
	fn independent_counters_and_cost() {
		let per_page = Decimal::new(5, 3);
		assert_eq!(
			measured_cost(Some(per_page * Decimal::from(4)), None),
			Some(20_000_000)
		);
		assert_eq!(measured_cost(Some(Decimal::ZERO), None), None);
		assert_eq!(measured_cost(Some(Decimal::ZERO), Some(0)), None);
		assert_eq!(measured_cost(Some(Decimal::ZERO), Some(42)), Some(0));
		assert_eq!(measured_cost(None, Some(42)), None);
	}
}
