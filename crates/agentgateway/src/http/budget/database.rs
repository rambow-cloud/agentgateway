use std::collections::HashMap;
use std::sync::Arc;
use std::time::Duration;

use anyhow::Context;
use chrono::Utc;
use rust_decimal::Decimal;
use rust_decimal::prelude::ToPrimitive;

use super::{
	BudgetCounter, BudgetLimitUnit, BudgetPolicy, NANODOLLARS_PER_USD, PendingBudgetUsage,
	PersistedBudgetUsage, UnixDate,
};

const XDS_DB_TIMEOUT: Duration = Duration::from_secs(12);
const FLUSH_INTERVAL: Duration = Duration::from_secs(5);
const SQLITE_SCHEMA: &str = concat!(
	include_str!("sqlite_schema.sql"),
	include_str!("standalone_migrations/0001_scopes.sql")
);
const SQLITE_UPSERT: &str = include_str!("sqlite_upsert.sql");
pub(super) const POSTGRES_UPSERT: &str = concat!(
	"INSERT INTO budget_usage (budget_id, window_start, window_end, unit, used_amount, updated_at) VALUES ($1, $2, $3, $4, $5, $6) ",
	include_str!("postgres_conflict.sql")
);
const BATCH_UPSERT: &str = concat!(
	"INSERT INTO budget_usage (budget_id, window_start, window_end, unit, used_amount, updated_at)
	SELECT budget_id, start_ms, end_ms, unit, amount, $6
	FROM unnest($1::text[], $2::bigint[], $3::bigint[], $4::text[], $5::bigint[])
	 AS batch(budget_id, start_ms, end_ms, unit, amount)
	ORDER BY budget_id ",
	include_str!("postgres_conflict.sql")
);
pub(super) const BATCH_SIZE: usize = 512;
/// Keeps budget migrations independent from other SQLx-managed schemas that may share the database.
pub(super) const POSTGRES_MIGRATIONS_TABLE: &str = "_agentgateway_budget_migrations";
/// Bounds how long schema setup waits on the migration lock or table locks before failing.
const POSTGRES_SCHEMA_LOCK_TIMEOUT: &str = "10s";

#[derive(Debug, Default)]
pub(super) struct FlushState {
	pub(super) writer: Option<uuid::Uuid>,
	// COMMIT can succeed even if the client loses its reply. Keep the exact
	// batch until we can re-submit it with the same idempotency key.
	pub(super) in_flight: Option<(uuid::Uuid, Vec<PendingBudgetUsage>)>,
}

impl BudgetPolicy {
	/// Try once before accepting requests so a healthy database is preloaded.
	/// A disconnected proxy enforces against memory while retrying in the background.
	pub async fn initialize_xds(self: &Arc<Self>, database: crate::database::BudgetDatabase) {
		if self.connect_xds(&database).await {
			return;
		}
		let policy = Arc::downgrade(self);
		tokio::spawn(async move {
			loop {
				tokio::time::sleep(FLUSH_INTERVAL).await;
				let Some(policy) = policy.upgrade() else {
					return;
				};
				if policy.connect_xds(&database).await {
					return;
				}
			}
		});
	}

	async fn connect_xds(self: &Arc<Self>, database: &crate::database::BudgetDatabase) -> bool {
		let attempt = async {
			let pool = database.connect().await?;
			self
				.initialize(pool)
				.await
				.context("failed to initialize budget schema or preload usage")
		};
		match tokio::time::timeout(XDS_DB_TIMEOUT, attempt).await {
			Ok(Ok(())) => tracing::info!(target: "budget", "xDS budget database schema is ready"),
			result => {
				// Only log the top-level context, never credentials or SQL driver errors.
				let reason = match result {
					Ok(Err(e)) => e.to_string(),
					_ => "budget database initialization timed out".to_owned(),
				};
				tracing::warn!(target: "budget", reason, "enforcing budgets in memory until reconnect");
				return false;
			},
		}
		true
	}

	/// Initializes and migrates the budget tables, prunes expired rows, preloads every persisted
	/// counter into memory, and starts the periodic flush task.
	pub async fn initialize(
		self: &Arc<Self>,
		pool: crate::database::DatabasePool,
	) -> anyhow::Result<()> {
		let now = Utc::now();
		match &pool {
			crate::database::DatabasePool::Sqlite(pool) => {
				sqlx::raw_sql(SQLITE_SCHEMA)
					.execute(pool)
					.await
					.context("failed to initialize budget database")?;
				let has_unit = sqlx::query_scalar::<_, i64>(
					"SELECT COUNT(*) FROM pragma_table_info('budget_usage') WHERE name = 'unit'",
				)
				.fetch_one(pool)
				.await
				.context("failed to inspect budget database schema")?;
				if has_unit == 0 {
					sqlx::query("ALTER TABLE budget_usage ADD COLUMN unit TEXT")
						.execute(pool)
						.await
						.context("failed to migrate budget database schema")?;
				}
				sqlx::query("DELETE FROM budget_usage WHERE window_end <= ?")
					.bind(now.timestamp_millis())
					.execute(pool)
					.await
					.context("failed to prune expired budget usage")?;
			},
			crate::database::DatabasePool::Postgres(pool) => {
				migrate_postgres(pool, self.xds_postgres).await?;
				if self.xds_postgres {
					sqlx::query("DELETE FROM budget_flush_receipts WHERE expires_at <= $1")
						.bind(now.timestamp_millis())
						.execute(pool)
						.await?;
				}
				// Pruning is idempotent and safe to run concurrently in postgres, so it runs after the
				// migration lock is released to keep that critical section short for other starting proxies.
				sqlx::query("DELETE FROM budget_usage WHERE window_end <= $1")
					.bind(now.timestamp_millis())
					.execute(pool)
					.await
					.context("failed to prune expired budget usage")?;
			},
		};
		let _guard = self.flush_lock.lock().await;
		let persisted = self
			.read_persisted(&pool)
			.await
			.context("failed to preload budget usage")?;
		if self.database.set(pool).is_err() {
			return Ok(());
		}
		self.reconcile(persisted, Utc::now());

		let policy = Arc::downgrade(self);
		tokio::spawn(async move {
			let mut interval = tokio::time::interval(FLUSH_INTERVAL);
			interval.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
			interval.tick().await;
			loop {
				interval.tick().await;
				let Some(policy) = policy.upgrade() else {
					return;
				};
				if let Err(err) = policy.flush().await {
					tracing::warn!(target: "budget", ?err, "failed to flush budget usage");
				}
			}
		});
		Ok(())
	}

	async fn read_persisted(
		&self,
		pool: &crate::database::DatabasePool,
	) -> anyhow::Result<HashMap<String, PersistedBudgetUsage>> {
		type Row = (String, i64, i64, Option<String>, i64, i64, Option<String>);
		const WITH_SCOPES: &str = "SELECT budget_id, window_start, window_end, unit, used_amount, updated_at, attribute_scope FROM budget_usage LEFT JOIN budget_attribute_scopes USING (budget_id)";
		const NATIVE: &str = "SELECT budget_id, window_start, window_end, unit, used_amount, updated_at, NULL::text FROM budget_usage";
		let rows = match pool {
			crate::database::DatabasePool::Sqlite(pool) => {
				sqlx::query_as::<_, Row>(WITH_SCOPES)
					.fetch_all(pool)
					.await?
			},
			crate::database::DatabasePool::Postgres(pool) => {
				sqlx::query_as::<_, Row>(if self.xds_postgres {
					NATIVE
				} else {
					WITH_SCOPES
				})
				.fetch_all(pool)
				.await?
			},
		};
		rows
			.into_iter()
			.map(
				|(budget_id, window_start, window_end, unit, used_amount, updated_at, scope)| {
					let scope = scope.filter(|text| super::attribute_id(text) == budget_id);
					Ok((
						budget_id,
						PersistedBudgetUsage {
							scope,
							window_start: UnixDate::from_timestamp_millis(window_start)
								.context("budget window start is out of range")?,
							window_end: UnixDate::from_timestamp_millis(window_end)
								.context("budget window end is out of range")?,
							unit: unit.as_deref().and_then(BudgetLimitUnit::from_database),
							used_amount,
							updated_at: UnixDate::from_timestamp_millis(updated_at)
								.context("budget update timestamp is out of range")?,
						},
					))
				},
			)
			.collect()
	}

	fn reconcile(&self, persisted: HashMap<String, PersistedBudgetUsage>, now: UnixDate) {
		for (budget_id, row) in &persisted {
			match self.counters.entry(budget_id.clone()) {
				dashmap::mapref::entry::Entry::Occupied(mut entry) => {
					entry.get_mut().reconcile(Some(row), now);
				},
				dashmap::mapref::entry::Entry::Vacant(entry) => {
					entry.insert(BudgetCounter::from_persisted(row));
				},
			}
		}
		for mut counter in self.counters.iter_mut() {
			if !persisted.contains_key(counter.key()) {
				counter.reconcile(None, now);
			}
		}
	}

	/// Snapshots nonzero per-counter deltas, atomically increments them in the database, subtracts
	/// only the successful snapshot, then reconciles totals written by concurrent workers.
	pub async fn flush(&self) -> anyhow::Result<()> {
		if self.xds_postgres {
			return tokio::time::timeout(XDS_DB_TIMEOUT, self.flush_inner())
				.await
				.context("budget database sync timed out")?;
		}
		self.flush_inner().await
	}

	async fn flush_inner(&self) -> anyhow::Result<()> {
		let Some(pool) = self.database.get() else {
			return Ok(());
		};
		let mut state = self.flush_lock.lock().await;
		if let crate::database::DatabasePool::Postgres(pg) = pool
			&& state.in_flight.is_some()
		{
			self.write_xds_batch(pg, &mut state).await?;
		}
		// Wildcard scopes are created lazily. An idle replica must still see
		// usage written by other replicas before its first matching request.
		if !self.xds_postgres
			&& self.attributes.read().unwrap().is_empty()
			&& !self
				.counters
				.iter()
				.any(|counter| counter.definition.is_some() || !counter.pending.is_zero())
		{
			return Ok(());
		}
		let updated_at = Utc::now();
		let mut pending = Vec::new();
		for mut counter in self.counters.iter_mut() {
			if counter.definition.is_some() {
				counter.refresh(updated_at);
			}
			if counter.pending.is_zero() {
				continue;
			}
			let unit = counter
				.unit
				.context("configured budget counter has no unit")?;
			let scaled = match unit {
				BudgetLimitUnit::Usd => counter.pending * Decimal::from(NANODOLLARS_PER_USD),
				BudgetLimitUnit::Tokens => counter.pending,
			};
			let used_amount = scaled
				.trunc()
				.to_i64()
				.context("budget usage exceeds database integer range")?;
			if used_amount == 0 {
				continue;
			}
			// Store labels only for local attribute budgets. Native scopes and
			// API key credentials are never written to the label column.
			let scope = counter
				.definition
				.as_ref()
				.filter(|_| !self.xds_postgres && counter.key().starts_with("attribute:"))
				.map(|d| d.api_key_id.clone());
			pending.push(PendingBudgetUsage {
				scope,
				budget_id: counter.key().clone(),
				window_start: counter.window_start,
				window_end: counter.window_end,
				unit,
				used_amount,
				flushed: match unit {
					BudgetLimitUnit::Usd => Decimal::new(used_amount, 9),
					BudgetLimitUnit::Tokens => Decimal::from(used_amount),
				},
			});
		}
		pending.sort_by(|a, b| {
			(&a.budget_id, a.window_start, a.window_end).cmp(&(
				&b.budget_id,
				b.window_start,
				b.window_end,
			))
		});

		if !pending.is_empty() {
			match pool {
				crate::database::DatabasePool::Sqlite(pool) => {
					let mut transaction = pool.begin().await?;
					for counter in &pending {
						sqlx::query(SQLITE_UPSERT)
							.bind(&counter.budget_id)
							.bind(counter.window_start.timestamp_millis())
							.bind(counter.window_end.timestamp_millis())
							.bind(counter.unit.as_str())
							.bind(counter.used_amount)
							.bind(updated_at.timestamp_millis())
							.execute(&mut *transaction)
							.await?;
						if let Some(scope) = &counter.scope {
							sqlx::query("INSERT INTO budget_attribute_scopes (budget_id,attribute_scope) VALUES (?,?) ON CONFLICT DO NOTHING")
								.bind(&counter.budget_id).bind(scope).execute(&mut *transaction).await?;
						}
					}
					transaction.commit().await?;
				},
				crate::database::DatabasePool::Postgres(pool) if self.xds_postgres => {
					// A timeout leaves only the current batch unconfirmed. Previously
					// committed chunks stay acknowledged and the rest remain pending.
					let mut items = std::mem::take(&mut pending).into_iter();
					while items.len() > 0 {
						state.in_flight = Some((
							uuid::Uuid::new_v4(),
							items.by_ref().take(BATCH_SIZE).collect(),
						));
						self.write_xds_batch(pool, &mut state).await?;
					}
				},
				crate::database::DatabasePool::Postgres(pool) => {
					let mut transaction = pool.begin().await?;
					write_counters(&mut transaction, &pending).await?;
					transaction.commit().await?;
				},
			}
		}
		self.acknowledge(pending);
		let persisted = self.read_persisted(pool).await?;
		self.reconcile(persisted, Utc::now());
		Ok(())
	}

	async fn write_xds_batch(
		&self,
		pool: &sqlx::PgPool,
		state: &mut FlushState,
	) -> anyhow::Result<()> {
		let (batch, items) = state.in_flight.as_ref().expect("pending budget batch");
		let writer = state.writer.get_or_insert_with(uuid::Uuid::new_v4);
		let expires = items
			.iter()
			.map(|item| item.window_end.timestamp_millis())
			.max()
			.expect("nonempty batch");
		let mut tx = pool.begin().await?;
		// The receipt and deltas commit together. One row per writer is sufficient
		// because flush_lock serializes batches, including retries and shutdown.
		let changed = sqlx::query(
			"INSERT INTO budget_flush_receipts (writer, batch, expires_at) VALUES ($1,$2,$3)
			ON CONFLICT (writer) DO UPDATE SET batch=excluded.batch,expires_at=excluded.expires_at
			WHERE budget_flush_receipts.batch <> excluded.batch",
		)
		.bind(*writer)
		.bind(*batch)
		.bind(expires)
		.execute(&mut *tx)
		.await?
		.rows_affected();
		if changed != 0 {
			write_counters(&mut tx, items).await?;
		}
		tx.commit().await?;
		self.acknowledge(state.in_flight.take().expect("committed budget batch").1);
		Ok(())
	}

	fn acknowledge(&self, pending: Vec<PendingBudgetUsage>) {
		for flushed in pending {
			let Some(mut counter) = self.counters.get_mut(&flushed.budget_id) else {
				continue;
			};
			if counter.window_start == flushed.window_start
				&& counter.window_end == flushed.window_end
				&& counter.unit == Some(flushed.unit)
			{
				counter.pending -= flushed.flushed;
			}
		}
	}

	/// Moves usage that older releases stored under the stable key id to the credential budget. Each row is
	/// deleted and, when it matches the configured unit and window length, written again through the
	/// regular upsert, so it follows the same window rules as any other write.
	///
	/// TODO: temporary migration; remove once releases that keyed budgets by stable id are no longer
	/// supported.
	pub(super) async fn move_legacy_rows(&self) -> anyhow::Result<()> {
		let Some(pool) = self.database.get() else {
			return Ok(());
		};
		{
			let _flush = self.flush_lock.lock().await;
			let mut moves = self
				.counters
				.iter()
				.filter_map(|counter| {
					let legacy_id = counter.definition.as_ref()?.legacy_id.clone()?;
					let rolling = i64::try_from(counter.rolling.as_millis()).ok()?;
					Some((legacy_id, counter.key().clone(), counter.unit?, rolling))
				})
				.collect::<Vec<_>>();
			// Only move preloaded rows that do not belong to an active credential.
			moves.retain(|(legacy_id, ..)| {
				self
					.counters
					.get(legacy_id)
					.is_some_and(|counter| counter.definition.is_none())
			});
			if moves.is_empty() {
				return Ok(());
			}
			// Proxies moving the same rows concurrently lock them in the same order.
			moves.sort_by(|a, b| (&a.0, &a.1).cmp(&(&b.0, &b.1)));
			match pool {
				crate::database::DatabasePool::Sqlite(pool) => {
					let mut transaction = pool.begin().await?;
					for (legacy_id, budget_id, unit, rolling) in &moves {
						let row = sqlx::query_as::<_, (i64, i64, Option<String>, i64, i64)>(
							"DELETE FROM budget_usage WHERE budget_id = ? \
							RETURNING window_start, window_end, unit, used_amount, updated_at",
						)
						.bind(legacy_id)
						.fetch_optional(&mut *transaction)
						.await?;
						let Some((window_start, window_end, row_unit, used_amount, updated_at)) = row else {
							continue;
						};
						if row_unit.as_deref() != Some(unit.as_str()) || window_end - window_start != *rolling {
							continue;
						}
						sqlx::query(SQLITE_UPSERT)
							.bind(budget_id)
							.bind(window_start)
							.bind(window_end)
							.bind(unit.as_str())
							.bind(used_amount)
							.bind(updated_at)
							.execute(&mut *transaction)
							.await?;
					}
					transaction.commit().await?;
				},
				crate::database::DatabasePool::Postgres(pool) => {
					let mut transaction = pool.begin().await?;
					for (legacy_id, budget_id, unit, rolling) in &moves {
						let row = sqlx::query_as::<_, (i64, i64, Option<String>, i64, i64)>(
							"DELETE FROM budget_usage WHERE budget_id = $1 \
							RETURNING window_start, window_end, unit, used_amount, updated_at",
						)
						.bind(legacy_id)
						.fetch_optional(&mut *transaction)
						.await?;
						let Some((window_start, window_end, row_unit, used_amount, updated_at)) = row else {
							continue;
						};
						if row_unit.as_deref() != Some(unit.as_str()) || window_end - window_start != *rolling {
							continue;
						}
						sqlx::query(POSTGRES_UPSERT)
							.bind(budget_id)
							.bind(window_start)
							.bind(window_end)
							.bind(unit.as_str())
							.bind(used_amount)
							.bind(updated_at)
							.execute(&mut *transaction)
							.await?;
					}
					transaction.commit().await?;
				},
			}
			// Drop the loaded copies of the moved rows; the flush loads the merged totals.
			for (legacy_id, ..) in &moves {
				self.counters.remove_if(legacy_id, |_, counter| {
					counter.definition.is_none() && counter.pending.is_zero()
				});
			}
		}
		self.flush().await
	}
}

async fn write_counters(
	conn: &mut sqlx::PgConnection,
	items: &[PendingBudgetUsage],
) -> anyhow::Result<()> {
	let now = Utc::now().timestamp_millis();
	for chunk in items.chunks(BATCH_SIZE) {
		let mut ids = Vec::new();
		let mut starts = Vec::new();
		let mut ends = Vec::new();
		let mut units = Vec::new();
		let mut amounts = Vec::new();
		let mut scope_ids = Vec::new();
		let mut scopes = Vec::new();
		for item in chunk {
			if item.window_end.timestamp_millis() <= now {
				continue;
			}
			ids.push(item.budget_id.as_str());
			starts.push(item.window_start.timestamp_millis());
			ends.push(item.window_end.timestamp_millis());
			units.push(item.unit.as_str());
			amounts.push(item.used_amount);
			if let Some(scope) = item.scope.as_deref() {
				scope_ids.push(item.budget_id.as_str());
				scopes.push(scope);
			}
		}
		if ids.is_empty() {
			continue;
		}
		sqlx::query(BATCH_UPSERT)
			.bind(ids)
			.bind(starts)
			.bind(ends)
			.bind(units)
			.bind(amounts)
			.bind(now)
			.execute(&mut *conn)
			.await?;
		if !scopes.is_empty() {
			sqlx::query(
				"INSERT INTO budget_attribute_scopes (budget_id,attribute_scope)
				SELECT * FROM unnest($1::text[], $2::text[]) ON CONFLICT DO NOTHING",
			)
			.bind(scope_ids)
			.bind(scopes)
			.execute(&mut *conn)
			.await?;
		}
	}
	Ok(())
}

/// Runs the budget migrations. The migrator serializes concurrent proxies with an advisory lock
/// and skips migrations already applied, so restarts do not take table locks.
async fn migrate_postgres(pool: &sqlx::PgPool, xds: bool) -> anyhow::Result<()> {
	let started = std::time::Instant::now();
	tracing::info!(
		target: "budget",
		lock_timeout = POSTGRES_SCHEMA_LOCK_TIMEOUT,
		"initializing budget database schema"
	);

	// Use one connection for all migration work, then close it so the session-scoped
	// lock_timeout and any advisory lock left behind after an error cannot leak into the pool.
	let mut connection = pool
		.acquire()
		.await
		.context("failed to acquire connection for budget database migration")?;
	connection.close_on_drop();
	sqlx::query("SELECT set_config('lock_timeout', $1, false)")
		.bind(POSTGRES_SCHEMA_LOCK_TIMEOUT)
		.execute(&mut *connection)
		.await
		.context("failed to configure budget database migration lock timeout")?;

	let mut migrator = sqlx_macros::migrate!("./src/http/budget/postgres_migrations");
	// Keep budget migrations independent from any other SQLx-managed schema that
	// may share this database.
	migrator.dangerous_set_table_name(POSTGRES_MIGRATIONS_TABLE);
	let mut result = migrator.run_direct(None, &mut *connection, false).await;
	if result.is_ok() {
		// Keep mode-specific migrations out of the shared history so earlier
		// proxies can still connect during a rollback.
		let (mut extra, table) = if xds {
			(
				sqlx_macros::migrate!("./src/http/budget/xds_migrations"),
				"_agentgateway_xds_budget_migrations",
			)
		} else {
			(
				sqlx_macros::migrate!("./src/http/budget/standalone_migrations"),
				"_agentgateway_standalone_budget_migrations",
			)
		};
		extra.dangerous_set_table_name(table);
		result = extra.run_direct(None, &mut *connection, false).await;
	}
	if let Err(err) = connection.close().await {
		tracing::warn!(target: "budget", ?err, "failed to close budget database migration connection");
	}
	match result {
		Ok(()) => {
			tracing::info!(target: "budget", elapsed = ?started.elapsed(), "budget database schema is ready");
			Ok(())
		},
		Err(err) => {
			tracing::error!(target: "budget", ?err, elapsed = ?started.elapsed(), "failed to migrate budget database schema");
			Err(err).context("failed to migrate budget database schema")
		},
	}
}

impl BudgetCounter {
	fn from_persisted(row: &PersistedBudgetUsage) -> Self {
		Self {
			definition: None,
			stored_scope: row.scope.clone(),
			amount: match row.unit {
				Some(BudgetLimitUnit::Usd) => Decimal::new(row.used_amount, 9),
				Some(BudgetLimitUnit::Tokens) => Decimal::from(row.used_amount),
				None => Decimal::ZERO,
			},
			pending: Decimal::ZERO,
			unit: row.unit,
			rolling: (row.window_end - row.window_start)
				.to_std()
				.unwrap_or(Duration::ZERO),
			window_start: row.window_start,
			window_end: row.window_end,
			updated_at: row.updated_at,
		}
	}

	fn reconcile(&mut self, row: Option<&PersistedBudgetUsage>, now: UnixDate) {
		if self.definition.is_none() {
			if let Some(row) = row {
				*self = Self::from_persisted(row);
			}
			return;
		}

		self.refresh(now);
		let row = row.filter(|row| {
			row.window_end > now
				&& row.window_start == self.window_start
				&& row.window_end == self.window_end
				&& row.unit == self.unit
		});
		let Some(row) = row else {
			self.amount = self.pending;
			return;
		};
		self.amount = match row.unit {
			Some(BudgetLimitUnit::Usd) => Decimal::new(row.used_amount, 9),
			Some(BudgetLimitUnit::Tokens) => Decimal::from(row.used_amount),
			None => Decimal::ZERO,
		} + self.pending;
		self.window_start = row.window_start;
		self.window_end = row.window_end;
		self.updated_at = self.updated_at.max(row.updated_at);
	}
}
