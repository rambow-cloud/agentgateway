//! PostgreSQL integration tests for budget schema setup.
//!
//! These tests run against the server named by `AGW_TEST_POSTGRES_URL` and are skipped when it is
//! unset, unless `AGW_TEST_REQUIRE_POSTGRES` is set. Each test creates its own database, so one
//! server can be reused across tests and runs. To run them locally:
//!
//! ```sh
//! docker run -d --name agw-test-postgres -e POSTGRES_PASSWORD=test \
//!   -p 127.0.0.1:55432:5432 postgres:17-alpine
//! until docker exec agw-test-postgres pg_isready -U postgres -h 127.0.0.1; do sleep 1; done
//! AGW_TEST_POSTGRES_URL=postgres://postgres:test@127.0.0.1:55432/postgres \
//!   cargo test -p agentgateway --lib budget::postgres_tests
//! docker rm -f agw-test-postgres
//! ```

use std::str::FromStr;
use std::sync::Arc;
use std::time::Duration;

use chrono::Utc;
use rust_decimal::Decimal;
use sqlx::postgres::{PgConnectOptions, PgPool, PgPoolOptions};

use super::*;
use crate::database::DatabasePool;

/// The `budget_usage` table as created before the `unit` column existed.
const LEGACY_SCHEMA: &str = r#"
CREATE TABLE budget_usage (
    budget_id TEXT PRIMARY KEY,
    window_start BIGINT NOT NULL,
    window_end BIGINT NOT NULL,
    used_amount BIGINT NOT NULL DEFAULT 0 CHECK (used_amount >= 0),
    updated_at BIGINT NOT NULL
);
"#;
/// The `budget_usage` table as created by releases that had the `unit` column but no migrations.
const UNTRACKED_SCHEMA: &str = r#"
CREATE TABLE budget_usage (
    budget_id TEXT PRIMARY KEY,
    window_start BIGINT NOT NULL,
    window_end BIGINT NOT NULL,
    unit TEXT NOT NULL,
    used_amount BIGINT NOT NULL DEFAULT 0 CHECK (used_amount >= 0),
    updated_at BIGINT NOT NULL
);
"#;
/// Proxies started at once in each round of the concurrent startup test.
const CONCURRENT_INITIALIZERS: usize = 8;
/// Rounds of the concurrent startup test, each against a fresh database.
const CONCURRENT_ROUNDS: usize = 3;

/// Reads an environment variable, treating an empty value as unset.
fn env_var(name: &str) -> Option<String> {
	std::env::var(name).ok().filter(|value| !value.is_empty())
}

struct TestPostgres {
	server: PgConnectOptions,
}

impl TestPostgres {
	/// Connects to the server `AGW_TEST_POSTGRES_URL` names, or returns `None` to skip the test
	/// when it is unset and `AGW_TEST_REQUIRE_POSTGRES` is not.
	fn from_env() -> Option<Self> {
		let Some(url) = env_var("AGW_TEST_POSTGRES_URL") else {
			assert!(
				env_var("AGW_TEST_REQUIRE_POSTGRES").is_none(),
				"AGW_TEST_REQUIRE_POSTGRES is set, but AGW_TEST_POSTGRES_URL is not"
			);
			eprintln!("skipping Postgres budget test because AGW_TEST_POSTGRES_URL is unset");
			return None;
		};
		let server = PgConnectOptions::from_str(&url).expect("invalid AGW_TEST_POSTGRES_URL");
		Some(Self { server })
	}

	/// Creates an empty database with a unique name starting with `prefix`, and returns the name.
	async fn create_database(&self, prefix: &str) -> String {
		let name = format!("{prefix}_{}", uuid::Uuid::new_v4().simple());
		let admin = PgPool::connect_with(self.server.clone()).await.unwrap();
		sqlx::raw_sql(sqlx::AssertSqlSafe(format!("CREATE DATABASE {name}")))
			.execute(&admin)
			.await
			.unwrap();
		admin.close().await;
		name
	}

	/// Opens a separate pool on database `name`, like a separate proxy would.
	async fn pool(&self, name: &str, max_connections: u32) -> PgPool {
		PgPoolOptions::new()
			.max_connections(max_connections)
			.connect_with(self.server.clone().database(name))
			.await
			.unwrap()
	}
}

async fn unit_column_count(pool: &PgPool) -> i64 {
	sqlx::query_scalar(
		"SELECT COUNT(*) FROM pg_attribute WHERE attrelid = 'budget_usage'::regclass \
		 AND attname = 'unit' AND NOT attisdropped",
	)
	.fetch_one(pool)
	.await
	.unwrap()
}

/// Several proxies sharing one database start at once. Without the advisory lock, concurrent
/// `CREATE TABLE IF NOT EXISTS` statements on a fresh database can fail and abort startup. The
/// legacy case checks that concurrent startups also all migrate an existing table.
#[tokio::test]
async fn concurrent_initializers_create_and_migrate_the_schema() {
	let Some(postgres) = TestPostgres::from_env() else {
		return;
	};
	for round in 0..CONCURRENT_ROUNDS {
		for (case, legacy) in [("fresh", false), ("legacy", true)] {
			let database = postgres
				.create_database(&format!("concurrent_{case}_{round}"))
				.await;
			let inspect = postgres.pool(&database, 1).await;
			if legacy {
				sqlx::raw_sql(LEGACY_SCHEMA)
					.execute(&inspect)
					.await
					.unwrap();
			}

			// Connect every pool first so the initializers start as close together as possible.
			let mut pools = Vec::with_capacity(CONCURRENT_INITIALIZERS);
			for _ in 0..CONCURRENT_INITIALIZERS {
				pools.push(postgres.pool(&database, 1).await);
			}
			// Each initializer has its own connection, so the server still runs them concurrently.
			let results = futures::future::join_all(pools.into_iter().map(|pool| async move {
				Arc::new(BudgetPolicy::default())
					.initialize(DatabasePool::Postgres(pool))
					.await
			}))
			.await;
			for (initializer, result) in results.into_iter().enumerate() {
				if let Err(err) = result {
					panic!("{case} round {round}: initializer {initializer} failed: {err:#}");
				}
			}

			assert_eq!(
				unit_column_count(&inspect).await,
				1,
				"{case} round {round}: unit column missing"
			);
			inspect.close().await;
		}
	}
}

/// Migrations set a session lock timeout and take a session advisory lock, then close their
/// connection, so neither may reach a connection the pool hands out afterwards.
#[tokio::test]
async fn schema_setup_does_not_leak_lock_settings_into_the_pool() {
	let Some(postgres) = TestPostgres::from_env() else {
		return;
	};
	let database = postgres.create_database("no_leak").await;
	// One connection, so a migration connection returned to the pool would be the one checked below.
	let pool = postgres.pool(&database, 1).await;
	let default_lock_timeout: String = sqlx::query_scalar("SHOW lock_timeout")
		.fetch_one(&pool)
		.await
		.unwrap();

	Arc::new(BudgetPolicy::default())
		.initialize(DatabasePool::Postgres(pool.clone()))
		.await
		.unwrap();

	let lock_timeout: String = sqlx::query_scalar("SHOW lock_timeout")
		.fetch_one(&pool)
		.await
		.unwrap();
	assert_eq!(lock_timeout, default_lock_timeout);
	let advisory_locks: i64 = sqlx::query_scalar(
		"SELECT COUNT(*) FROM pg_locks WHERE locktype = 'advisory' \
		 AND database = (SELECT oid FROM pg_database WHERE datname = current_database())",
	)
	.fetch_one(&pool)
	.await
	.unwrap();
	assert_eq!(advisory_locks, 0);
}

/// Starting against a table that already has the current columns must not take the
/// ACCESS EXCLUSIVE lock of `ALTER TABLE`, which would wait on running proxies' open transactions.
/// Covers both a restart (migrations already recorded) and the first upgrade of a database from a
/// release without a migrations table (migrations apply over the existing table).
#[tokio::test]
async fn startup_does_not_wait_on_open_readers() {
	let Some(postgres) = TestPostgres::from_env() else {
		return;
	};
	for case in ["restart", "upgrade"] {
		let database = postgres
			.create_database(&format!("open_reader_{case}"))
			.await;
		let setup = postgres.pool(&database, 1).await;
		if case == "restart" {
			Arc::new(BudgetPolicy::default())
				.initialize(DatabasePool::Postgres(setup))
				.await
				.unwrap();
		} else {
			sqlx::raw_sql(UNTRACKED_SCHEMA)
				.execute(&setup)
				.await
				.unwrap();
			setup.close().await;
		}

		// A running proxy's transaction that has read the table holds ACCESS SHARE until it ends.
		let running = postgres.pool(&database, 1).await;
		let mut reader = running.begin().await.unwrap();
		sqlx::query("SELECT COUNT(*) FROM budget_usage")
			.execute(&mut *reader)
			.await
			.unwrap();

		let starting = Arc::new(BudgetPolicy::default());
		let started = tokio::time::timeout(
			Duration::from_secs(5),
			starting.initialize(DatabasePool::Postgres(postgres.pool(&database, 1).await)),
		)
		.await
		.unwrap_or_else(|_| panic!("{case}: schema setup waited on an open reader"));
		started.unwrap_or_else(|err| panic!("{case}: schema setup failed: {err:#}"));
		reader.rollback().await.unwrap();
	}
}

/// Databases set up by releases without a migrations table must upgrade in place: the migrations
/// apply over the existing table, keep its rows, and are recorded so later restarts skip them.
#[tokio::test]
async fn upgrade_from_untracked_schema_keeps_rows() {
	let Some(postgres) = TestPostgres::from_env() else {
		return;
	};
	for (case, schema, unit_insert) in [
		("legacy", LEGACY_SCHEMA, ""),
		("untracked", UNTRACKED_SCHEMA, "'Tokens', "),
	] {
		let database = postgres.create_database(&format!("upgrade_{case}")).await;
		let pool = postgres.pool(&database, 2).await;
		sqlx::raw_sql(schema).execute(&pool).await.unwrap();
		let unit_column = if unit_insert.is_empty() { "" } else { "unit, " };
		sqlx::raw_sql(sqlx::AssertSqlSafe(format!(
			"INSERT INTO budget_usage (budget_id, window_start, window_end, {unit_column}used_amount, \
			 updated_at) VALUES ('kept', 0, {window_end}, {unit_insert}7, 0)",
			window_end = (Utc::now() + chrono::Duration::days(1)).timestamp_millis(),
		)))
		.execute(&pool)
		.await
		.unwrap();

		Arc::new(BudgetPolicy::default())
			.initialize(DatabasePool::Postgres(pool.clone()))
			.await
			.unwrap_or_else(|err| panic!("{case}: upgrade failed: {err:#}"));

		assert_eq!(
			unit_column_count(&pool).await,
			1,
			"{case}: unit column missing"
		);
		let kept: i64 =
			sqlx::query_scalar("SELECT used_amount FROM budget_usage WHERE budget_id = 'kept'")
				.fetch_one(&pool)
				.await
				.unwrap();
		assert_eq!(kept, 7, "{case}: existing row lost");
		let applied: i64 = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
			"SELECT COUNT(*) FROM {} WHERE success",
			super::database::POSTGRES_MIGRATIONS_TABLE
		)))
		.fetch_one(&pool)
		.await
		.unwrap();
		assert_eq!(applied, 2, "{case}: migrations not recorded");
		pool.close().await;
	}
}

/// Pruning runs after the migrations finish; expired rows must still be removed and
/// live rows preloaded into the in-memory counters.
#[tokio::test]
async fn initialization_prunes_expired_rows_and_preloads_live_ones() {
	let Some(postgres) = TestPostgres::from_env() else {
		return;
	};
	let database = postgres.create_database("prune").await;
	let pool = postgres.pool(&database, 2).await;
	Arc::new(BudgetPolicy::default())
		.initialize(DatabasePool::Postgres(pool.clone()))
		.await
		.unwrap();

	let budget = Budget {
		name: "window".to_string(),
		limit: BudgetLimit {
			unit: BudgetLimitUnit::Tokens,
			amount: BudgetAmount(Decimal::from(100)),
		},
		window: Some(BudgetWindow {
			rolling: Duration::from_secs(60 * 60),
		}),
		on_budget_exceeded: BudgetExceededAction::Block,
		notifications: Vec::new(),
	};
	let now = Utc::now();
	let (window_start, window_end) = budget_window(now, Duration::from_secs(60 * 60)).unwrap();
	sqlx::query(
		"INSERT INTO budget_usage (budget_id, window_start, window_end, unit, used_amount, updated_at) \
		 VALUES ('preloaded', $1, $2, 'Tokens', 9, $3), ('expired', 0, 1, 'Tokens', 8, 0)",
	)
	.bind(window_start.timestamp_millis())
	.bind(window_end.timestamp_millis())
	.bind(now.timestamp_millis())
	.execute(&pool)
	.await
	.unwrap();

	let restarted = Arc::new(BudgetPolicy::default());
	restarted.counters.insert(
		"preloaded".to_string(),
		BudgetCounter::configured(
			&BudgetDefinition {
				kubernetes_window: None,
				api_key_id: "key".to_string(),
				api_key: "key".to_string(),
				budget,
				legacy_id: None,
			},
			now,
		)
		.unwrap(),
	);
	restarted
		.initialize(DatabasePool::Postgres(pool.clone()))
		.await
		.unwrap();

	assert_eq!(
		restarted.counters.get("preloaded").unwrap().amount,
		Decimal::from(9),
	);
	let remaining: Vec<String> =
		sqlx::query_scalar("SELECT budget_id FROM budget_usage ORDER BY budget_id")
			.fetch_all(&pool)
			.await
			.unwrap();
	assert_eq!(remaining, vec!["preloaded".to_string()]);
}

#[tokio::test]
async fn upsert_ignores_stale_windows_and_accepts_reconfigured_ones() {
	let Some(postgres) = TestPostgres::from_env() else {
		return;
	};
	let database = postgres.create_database("upsert").await;
	let pool = postgres.pool(&database, 2).await;
	Arc::new(BudgetPolicy::default())
		.initialize(DatabasePool::Postgres(pool.clone()))
		.await
		.unwrap();

	super::tests::assert_upsert_cases!(
		&pool,
		super::database::POSTGRES_UPSERT,
		"SELECT window_start, window_end, used_amount FROM budget_usage WHERE budget_id = $1"
	);
}

/// TODO: temporary migration from stable key ids, see `BudgetPolicy::move_legacy_rows`.
/// Two upgraded proxies share a database holding usage written under the key hash. Both move it
/// at once, so it must be moved exactly once.
#[tokio::test]
async fn stable_key_usage_is_moved_once_across_proxies() {
	let Some(postgres) = TestPostgres::from_env() else {
		return;
	};
	let database = postgres.create_database("legacy").await;
	let pool = postgres.pool(&database, 2).await;
	Arc::new(BudgetPolicy::default())
		.initialize(DatabasePool::Postgres(pool.clone()))
		.await
		.unwrap();

	let keys: crate::http::apikey::LocalAPIKeys = serde_json::from_value(serde_json::json!({
		"keys": [{
			"key": "sk-upgraded",
			"metadata": {"name": "upgraded", "agentgateway.dev/id": "upgraded-id"},
			"budgets": [{
				"name": "lifetime",
				"limit": {"unit": "Tokens", "amount": 100},
				"onBudgetExceeded": "Block"
			}]
		}]
	}))
	.unwrap();
	let authentication = keys.compile().unwrap();
	let (key_hash, key) = authentication.users.iter().next().unwrap();
	let budgets = key.budgets.clone().unwrap();
	let current_id = budget_id(&budgets.api_key_id, &budgets.budgets[0]);
	let legacy_id = budget_id(key.management_id(key_hash), &budgets.budgets[0]);

	let (window_start, window_end) = budget_window(Utc::now(), UNBOUNDED_WINDOW).unwrap();
	for (id, used_amount) in [(&legacy_id, 7), (&current_id, 1)] {
		sqlx::query(
			"INSERT INTO budget_usage (budget_id, window_start, window_end, unit, used_amount, updated_at) \
			 VALUES ($1, $2, $3, 'Tokens', $4, 0)",
		)
		.bind(id)
		.bind(window_start.timestamp_millis())
		.bind(window_end.timestamp_millis())
		.bind(used_amount)
		.execute(&pool)
		.await
		.unwrap();
	}
	let start = || async {
		let policy = Arc::new(BudgetPolicy::default());
		policy
			.initialize(DatabasePool::Postgres(postgres.pool(&database, 2).await))
			.await
			.unwrap();
		policy.register(&authentication.users, true).unwrap();
		policy
	};

	let (first, second) = (start().await, start().await);
	let (a, b) = tokio::join!(first.move_legacy_rows(), second.move_legacy_rows());
	a.unwrap();
	b.unwrap();
	let rows = sqlx::query_as::<_, (String, i64)>(
		"SELECT budget_id, used_amount FROM budget_usage ORDER BY budget_id",
	)
	.fetch_all(&pool)
	.await
	.unwrap();
	assert_eq!(rows, vec![(current_id.clone(), 8)]);
	for policy in [&first, &second] {
		assert_eq!(
			policy.counters.get(&current_id).unwrap().amount,
			Decimal::from(8)
		);
	}
}

#[tokio::test]
async fn calendar_usage_is_shared_across_pools_and_survives_restart() {
	let Some(postgres) = TestPostgres::from_env() else {
		return;
	};
	let database = postgres.create_database("calendar").await;
	let start = async || {
		let policy = Arc::new(BudgetPolicy::new(true));
		policy
			.initialize(DatabasePool::Postgres(postgres.pool(&database, 1).await))
			.await
			.unwrap();
		policy
	};
	let a = start().await;
	let b = start().await;
	let scoped = calendar_group("red", "America/Los_Angeles");
	a.register_scope(&scoped).unwrap();

	let mut usage = LLMContext::from(crate::llm::LLMRequest::default());
	usage.total_tokens = Some(6);
	a.settle(&scoped, &usage);

	a.flush().await.unwrap();
	b.flush().await.unwrap();
	// The second proxy did not have a matching request before syncing.
	b.register_scope(&scoped).unwrap();
	assert!(b.status(None).unwrap().budgets.is_empty());
	a.flush().await.unwrap();
	for proxy in [&a, &b] {
		assert!(proxy.check(&scoped, Utc::now()).unwrap().is_some());
	}
	drop((a, b));
	let restarted = start().await;
	restarted.register_scope(&scoped).unwrap();
	assert!(restarted.check(&scoped, Utc::now()).unwrap().is_some());
	for independent in [
		calendar_group("blue", "America/Los_Angeles"),
		calendar_group("red", "America/Vancouver"),
	] {
		restarted.register_scope(&independent).unwrap();
		assert!(restarted.check(&independent, Utc::now()).unwrap().is_none());
	}
}

fn calendar_group(namespace: &str, zone: &str) -> MatchedBudgets {
	let name = format!("{namespace}/team/monthly");
	MatchedBudgets {
		entry_id: None,
		kubernetes_window: Some(KubernetesWindow::new("Month", "Calendar", Some(zone)).unwrap()),
		attribute: true,
		api_key: String::new(),
		api_key_id: serde_json::to_string(&(&name, [("user", "alice")])).unwrap(),
		budgets: vec![Budget {
			name,
			limit: BudgetLimit {
				unit: BudgetLimitUnit::Tokens,
				amount: BudgetAmount(Decimal::from(5)),
			},
			window: None,
			on_budget_exceeded: BudgetExceededAction::Block,
			notifications: Vec::new(),
		}],
	}
}

#[tokio::test]
async fn postgres_disconnected_proxies_recover_and_retry_unknown_commits() {
	let Some(postgres) = TestPostgres::from_env() else {
		return;
	};
	let db = postgres.create_database("disconnect").await;
	let admin = PgPool::connect_with(postgres.server.clone()).await.unwrap();
	let online = async |allow: bool| {
		sqlx::raw_sql(sqlx::AssertSqlSafe(format!(
			"ALTER DATABASE {db} ALLOW_CONNECTIONS {allow}"
		)))
		.execute(&admin)
		.await
		.unwrap();
		if !allow {
			sqlx::query("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=$1")
				.bind(&db)
				.execute(&admin)
				.await
				.unwrap();
		}
	};
	let cfg = crate::database::BudgetDatabase {
		options: postgres.server.clone().database(&db),
		max_connections: Some(1),
	};
	let group = calendar_group("red", "UTC");
	let id = group.id(&group.budgets[0]);
	let charge = |policy: &BudgetPolicy, n| {
		let mut usage = LLMContext::from(crate::llm::LLMRequest::default());
		usage.total_tokens = Some(n);
		policy.settle(&group, &usage);
	};
	let first = Arc::new(BudgetPolicy::new(true));
	first.initialize_xds(cfg.clone()).await;
	first.register_scope(&group).unwrap();
	charge(&first, 2);
	first.flush().await.unwrap();

	online(false).await;
	let second = Arc::new(BudgetPolicy::new(true));
	second.initialize_xds(cfg).await;
	assert!(second.database.get().is_none());
	second.register_scope(&group).unwrap();
	assert!(second.check(&group, Utc::now()).unwrap().is_none());
	charge(&second, 5);
	assert!(second.check(&group, Utc::now()).unwrap().is_some());
	charge(&first, 3);
	assert!(first.flush().await.is_err());
	assert!(first.check(&group, Utc::now()).unwrap().is_some());
	online(true).await;
	tokio::time::timeout(Duration::from_secs(16), async {
		while second.database.get().is_none() {
			tokio::time::sleep(Duration::from_millis(50)).await;
		}
	})
	.await
	.unwrap();
	let (a, b) = tokio::join!(first.flush(), second.flush());
	a.unwrap();
	b.unwrap();
	first.flush().await.unwrap();
	assert_eq!(first.counters.get(&id).unwrap().amount, Decimal::from(10));

	// Recreate the state after a successful commit whose reply never arrived.
	let inspect = postgres.pool(&db, 1).await;
	let writer = first.flush_lock.lock().await.writer.unwrap();
	let batch =
		sqlx::query_scalar::<_, uuid::Uuid>("SELECT batch FROM budget_flush_receipts WHERE writer=$1")
			.bind(writer)
			.fetch_one(&inspect)
			.await
			.unwrap();
	{
		let mut state = first.flush_lock.lock().await;
		let mut counter = first.counters.get_mut(&id).unwrap();
		counter.pending = Decimal::from(3);

		state.in_flight = Some((
			batch,
			vec![PendingBudgetUsage {
				scope: None,
				budget_id: id.clone(),
				window_start: counter.window_start,
				window_end: counter.window_end,
				unit: BudgetLimitUnit::Tokens,
				used_amount: 3,
				flushed: Decimal::from(3),
			}],
		));
	}
	charge(&first, 1);
	for proxy in [&first, &second] {
		proxy.flush().await.unwrap();
		assert_eq!(proxy.counters.get(&id).unwrap().amount, Decimal::from(11));
		assert!(proxy.counters.get(&id).unwrap().pending.is_zero());
	}
}

#[tokio::test]
async fn locked_database_does_not_block_xds_startup_or_sync() {
	let Some(postgres) = TestPostgres::from_env() else {
		return;
	};
	let db = postgres.create_database("locked").await;
	let cfg = crate::database::BudgetDatabase {
		options: postgres.server.clone().database(&db),
		max_connections: Some(1),
	};
	let existing = Arc::new(BudgetPolicy::new(true));
	existing.initialize_xds(cfg.clone()).await;
	let group = calendar_group("red", "UTC");
	existing.register_scope(&group).unwrap();
	let inspect = postgres.pool(&db, 1).await;
	let mut lock = inspect.begin().await.unwrap();
	sqlx::query("LOCK TABLE budget_usage IN ACCESS EXCLUSIVE MODE")
		.execute(&mut *lock)
		.await
		.unwrap();
	let mut usage = LLMContext::from(crate::llm::LLMRequest::default());
	usage.total_tokens = Some(7);
	existing.settle(&group, &usage);
	let starting = Arc::new(BudgetPolicy::new(true));
	let (_, failed) = tokio::time::timeout(Duration::from_secs(15), async {
		tokio::join!(starting.initialize_xds(cfg), existing.flush())
	})
	.await
	.expect("blocked SQL must time out");
	assert!(failed.is_err());
	assert!(starting.database.get().is_none());
	assert!(existing.check(&group, Utc::now()).unwrap().is_some());
	lock.rollback().await.unwrap();
	tokio::time::timeout(Duration::from_secs(24), async {
		loop {
			if existing.flush().await.is_ok() && starting.database.get().is_some() {
				break;
			}
			tokio::time::sleep(Duration::from_millis(200)).await;
		}
	})
	.await
	.unwrap();
	starting.flush().await.unwrap();
	starting.register_scope(&group).unwrap();
	assert_eq!(
		starting
			.counters
			.get(&group.id(&group.budgets[0]))
			.unwrap()
			.amount,
		Decimal::from(7)
	);
}

#[tokio::test]
async fn xds_flush_makes_progress_before_blocked_batch_and_resumes() {
	let Some(postgres) = TestPostgres::from_env() else {
		return;
	};
	let db = postgres.create_database("batches").await;
	let policy = Arc::new(BudgetPolicy::new(true));
	let inspect = postgres.pool(&db, 2).await;
	policy
		.initialize(DatabasePool::Postgres(postgres.pool(&db, 1).await))
		.await
		.unwrap();
	let mut usage = LLMContext::from(crate::llm::LLMRequest::default());
	usage.total_tokens = Some(2);
	let mut ids = Vec::new();
	for i in 0..=super::database::BATCH_SIZE {
		let mut group = calendar_group(&format!("ns-{i}"), "UTC");
		// Locally configured attribute budgets can share this xDS pool.
		// The first batch must commit without the Standalone scope table.
		if i == 0 {
			group.kubernetes_window = None;
		}
		policy.register_scope(&group).unwrap();
		policy.settle(&group, &usage);
		ids.push(group.id(&group.budgets[0]));
	}
	let mut lock = inspect.begin().await.unwrap();
	sqlx::query("INSERT INTO budget_usage VALUES ($1,0,1,'Tokens',0,0)")
		.bind(ids.iter().max().unwrap())
		.execute(&mut *lock)
		.await
		.unwrap();
	let count = async || {
		sqlx::query_scalar::<_, i64>("SELECT COUNT(*) FROM budget_usage WHERE used_amount=2")
			.fetch_one(&inspect)
			.await
			.unwrap()
	};
	{
		let flush = policy.flush();
		tokio::pin!(flush);
		tokio::select! {
			result=&mut flush=>panic!("last batch should wait for lock: {result:?}"),
			_ = async {while count().await==0 {tokio::time::sleep(Duration::from_millis(20)).await;}}=>{}
			_ = tokio::time::sleep(Duration::from_secs(4))=>panic!("no progress"),
		}
	}
	assert_eq!(count().await, super::database::BATCH_SIZE as i64);
	lock.rollback().await.unwrap();
	policy.flush().await.unwrap();
	assert_eq!(count().await, ids.len() as i64);
}

#[tokio::test]
async fn scoped_usage_and_reset_cross_postgres_replicas() {
	let Some(postgres) = TestPostgres::from_env() else {
		return;
	};
	let database = postgres.create_database("scopes").await;
	super::attributes::tests::check_scope_reset(
		DatabasePool::Postgres(postgres.pool(&database, 2).await),
		DatabasePool::Postgres(postgres.pool(&database, 2).await),
	)
	.await;
}
