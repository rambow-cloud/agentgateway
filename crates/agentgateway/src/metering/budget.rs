use super::*;
use crate::http::budget::{
	BudgetAmount, BudgetExceeded, BudgetExceededAction, BudgetLimit, BudgetLimitUnit,
};
use sqlx::Row;

#[apply(schema_de!)]
pub struct TeamBudget {
	pub name: String,
	pub subject: BudgetSubject,
	pub limit: BudgetLimit,
	/// Maximum liability charged to this budget for a single logical request.
	pub reserve: BudgetAmount,
	pub on_budget_exceeded: BudgetExceededAction,
	/// IANA zone for the first day of each calendar month.
	pub time_zone: String,
	/// Release a stranded hold after this many seconds.
	#[serde(default = "timeout")]
	pub timeout_seconds: u32,
	/// Percentages notified once per budget and month.
	#[serde(default = "thresholds")]
	pub thresholds: Vec<i16>,
}
fn timeout() -> u32 {
	300
}
fn thresholds() -> Vec<i16> {
	vec![80, 100]
}

#[apply(schema_de!)]
pub struct BudgetSubject {
	pub organization: String,
	/// Omit to share one organization-wide limit across workspaces.
	pub workspace: Option<String>,
	/// Restrict this limit to one subject across all their keys.
	pub user: Option<String>,
}

impl TeamBudget {
	fn units(&self, amount: BudgetAmount) -> anyhow::Result<i64> {
		let d = amount.decimal();
		let n = match self.limit.unit {
			BudgetLimitUnit::Tokens => {
				ensure!(d.fract().is_zero(), "expected whole tokens");
				d.to_i64()
			},
			BudgetLimitUnit::Usd => {
				ensure!(
					d.normalize().scale() <= 9,
					"USD supports nine decimal places"
				);
				nanos(d)
			},
		};
		n.filter(|v| *v > 0).context("invalid team budget amount")
	}
}

pub(super) fn validate(rules: &[TeamBudget]) -> anyhow::Result<()> {
	let mut names = std::collections::HashSet::new();
	for b in rules {
		ensure!(
			crate::rbac::valid(&b.name)
				&& crate::rbac::valid(&b.subject.organization)
				&& b
					.subject
					.workspace
					.as_deref()
					.is_none_or(crate::rbac::valid)
				&& b.subject.user.as_deref().is_none_or(crate::rbac::valid)
				&& names.insert((
					&b.subject.organization,
					&b.subject.workspace,
					&b.subject.user,
					&b.name
				))
				&& b.thresholds.iter().all(|v| (1..=100).contains(v))
				&& (1..=86400).contains(&b.timeout_seconds)
				&& b.units(b.reserve)? <= b.units(b.limit.amount)?,
			"invalid or duplicate team budget {}",
			b.name
		);
	}
	Ok(())
}

pub(super) async fn initialize(pool: &PgPool, rules: &[TeamBudget]) -> anyhow::Result<()> {
	for b in rules {
		let found: bool =
			sqlx::query_scalar("SELECT EXISTS(SELECT 1 FROM pg_timezone_names WHERE name=$1)")
				.bind(&b.time_zone)
				.fetch_one(pool)
				.await?;
		ensure!(found, "unknown budget timezone {}", b.time_zone);
	}
	Ok(())
}

pub(super) async fn reserve(
	pool: &PgPool,
	event: &Event,
	rules: &[TeamBudget],
) -> Result<Option<tokio_util::sync::DropGuard>, ProxyError> {
	let scope = event
		.scope
		.as_ref()
		.ok_or(ProxyError::AuthorizationFailed)?;
	let matching: Vec<_> = rules
		.iter()
		.filter(|b| {
			b.subject.organization == scope.organization
				&& b
					.subject
					.user
					.as_ref()
					.is_none_or(|user| user == &scope.user)
				&& b
					.subject
					.workspace
					.as_ref()
					.is_none_or(|ws| ws == &scope.workspace)
		})
		.collect();
	let Some(seconds) = matching.iter().map(|b| b.timeout_seconds).min() else {
		return Ok(None);
	};
	match tokio::time::timeout(
		Duration::from_secs(3),
		admit(pool, event, &scope.organization, &matching),
	)
	.await
	{
		Ok(Ok(true)) => {
			let cancel = tokio_util::sync::CancellationToken::new();
			let guard = cancel.clone().drop_guard();
			let pool = pool.clone();
			let id = event.id.clone();
			tokio::spawn(async move {
				loop {
					tokio::select! {
							_ = cancel.cancelled() => break,
							_ = tokio::time::sleep(Duration::from_millis(u64::from(seconds)*300)) => {}
					}
					if let Err(e) = sqlx::query("UPDATE agw_team_holds SET expires_at=clock_timestamp()+make_interval(secs=>$2) WHERE event_id=$1 AND state='pending'")
                        .bind(&id).bind(f64::from(seconds)).execute(&pool).await {
                        tracing::warn!(error=%e, "budget renewal failed");
                    }
				}
			});
			Ok(Some(guard))
		},
		Ok(Ok(false)) => Err(BudgetExceeded { retry_after: None }.into()),
		Ok(Err(error)) => {
			tracing::warn!(%error, "team budget admission failed");
			Err(ProxyError::MeteringUnavailable)
		},
		Err(_) => {
			tracing::warn!("team budget admission timed out");
			Err(ProxyError::MeteringUnavailable)
		},
	}
}

async fn expire(tx: &mut sqlx::Transaction<'_, sqlx::Postgres>, org: &str) -> anyhow::Result<()> {
	sqlx::query(
		"WITH released AS (
        UPDATE agw_team_holds h SET state='expired' FROM agw_team_months m
        WHERE h.bucket=m.id AND m.organization=$1 AND h.state='pending' AND h.expires_at<=now()
        RETURNING h.bucket,h.amount
    ), amounts AS (SELECT bucket,sum(amount)::bigint amount FROM released GROUP BY bucket)
    UPDATE agw_team_months m SET reserved=reserved-a.amount FROM amounts a WHERE m.id=a.bucket",
	)
	.bind(org)
	.execute(&mut **tx)
	.await?;
	Ok(())
}

pub(super) async fn cleanup(pool: &PgPool) -> anyhow::Result<()> {
	let orgs:Vec<String>=sqlx::query_scalar("SELECT DISTINCT m.organization FROM agw_team_months m JOIN agw_team_holds h ON h.bucket=m.id WHERE h.state='pending' AND h.expires_at<=now()").fetch_all(pool).await?;
	let mut last_err = None;
	for org in orgs {
		let res: anyhow::Result<()> = async {
			let mut tx = pool.begin().await?;
			lock_period(&mut tx, &org).await?;
			expire(&mut tx, &org).await?;
			tx.commit().await?;
			Ok(())
		}
		.await;
		if let Err(error) = res {
			tracing::warn!(%org, %error, "expired team budget hold cleanup failed");
			last_err = Some(error);
		}
	}
	if let Some(error) = last_err {
		return Err(error);
	}
	Ok(())
}

async fn admit(
	pool: &PgPool,
	event: &Event,
	org: &str,
	rules: &[&TeamBudget],
) -> anyhow::Result<bool> {
	let mut tx = pool.begin().await?;
	lock_period(&mut tx, org).await?;
	expire(&mut tx, org).await?;
	// The entire matching set succeeds or fails as one transaction.
	for b in rules {
		let ceiling = b.units(b.limit.amount)?;
		let amount = b.units(b.reserve)?;
		let mode = b.on_budget_exceeded.as_str();
		let unit = b.limit.unit.as_str();
		let row=sqlx::query("INSERT INTO agw_team_months(organization,workspace,name,period,zone,unit,ceiling,mode,principal)
            VALUES($1,$2,$3,to_char(to_timestamp($8::bigint/1000.0) AT TIME ZONE $4,'YYYY-MM'),$4,$5,$6,$7,$9)
            ON CONFLICT(organization,workspace,principal,name,period) DO UPDATE SET name=excluded.name
            WHERE agw_team_months.zone=excluded.zone AND agw_team_months.ceiling=excluded.ceiling AND agw_team_months.unit=excluded.unit AND agw_team_months.mode=excluded.mode
            RETURNING id, used, reserved, overflow")
            .bind(org).bind(b.subject.workspace.as_deref().unwrap_or("")).bind(&b.name).bind(&b.time_zone)
            .bind(unit).bind(ceiling).bind(mode).bind(event.started_ms)
            .bind(b.subject.user.as_deref().unwrap_or("")).fetch_one(&mut *tx).await?;
		let bucket: i64 = row.get("id");
		let inserted = sqlx::query(
			"INSERT INTO agw_team_holds(event_id,bucket,amount,expires_at,thresholds)
            VALUES ($1,$2,$3,clock_timestamp()+make_interval(secs=>$4),$5) ON CONFLICT DO NOTHING",
		)
		.bind(&event.id)
		.bind(bucket)
		.bind(amount)
		.bind(f64::from(b.timeout_seconds))
		.bind(&b.thresholds)
		.execute(&mut *tx)
		.await?;
		if inserted.rows_affected() == 0 {
			continue;
		}
		if mode == "Block"
			&& i128::from(row.get::<i64, _>("used"))
				+ i128::from(row.get::<i64, _>("reserved"))
				+ i128::from(row.get::<i64, _>("overflow"))
				+ i128::from(amount)
				> i128::from(ceiling)
		{
			return Ok(false);
		}
		sqlx::query("UPDATE agw_team_months SET reserved=reserved+$2 WHERE id=$1")
			.bind(bucket)
			.bind(amount)
			.execute(&mut *tx)
			.await?;
	}
	tx.commit().await?;
	Ok(true)
}

pub(super) async fn settle(
	tx: &mut sqlx::Transaction<'_, sqlx::Postgres>,
	event: &Event,
) -> anyhow::Result<()> {
	let rows=sqlx::query("SELECT h.bucket,h.amount,h.thresholds,h.state,m.unit,m.ceiling,m.mode
        FROM agw_team_holds h JOIN agw_team_months m ON m.id=h.bucket WHERE h.event_id=$1 AND h.state IN ('pending','expired')
        ORDER BY h.bucket FOR UPDATE")
        .bind(&event.id).fetch_all(&mut **tx).await?;
	for row in rows {
		let bucket: i64 = row.get("bucket");
		let amount: i64 = row.get("amount");
		let unit: &str = row.get("unit");
		let ceiling: i64 = row.get("ceiling");
		let held = if row.get::<&str, _>("state") == "pending" {
			amount
		} else {
			0
		};
		let mut unknown = false;
		let mut measured = 0i64;
		for a in &event.attempts {
			let value = if unit == "USD" { a.nanos } else { a.tokens };
			if let Some(v) = value {
				measured = measured.checked_add(v).context("amount overflow")?
			} else {
				unknown = true
			}
		}
		// Only a pending hold releases reserved units. Late and over-reserve
		// provider usage still counts against subsequent admissions.
		let charge = if row.get::<&str, _>("mode") == "Block" {
			if unknown {
				amount
			} else {
				measured.min(amount)
			}
		} else {
			measured
		};
		let overflow = (measured - charge).max(0);
		let used:i64=sqlx::query_scalar("UPDATE agw_team_months SET reserved=reserved-$2,used=used+$3,overflow=overflow+$4,unknown=unknown+$5 WHERE id=$1 RETURNING used+overflow")
            .bind(bucket).bind(held).bind(charge).bind(overflow).bind(i64::from(unknown)).fetch_one(&mut **tx).await?;
		sqlx::query("UPDATE agw_team_holds SET state='settled' WHERE bucket=$1 AND event_id=$2")
			.bind(bucket)
			.bind(&event.id)
			.execute(&mut **tx)
			.await?;
		for threshold in row.get::<Vec<i16>, _>("thresholds") {
			if i128::from(used) * 100 >= i128::from(ceiling) * i128::from(threshold) {
				sqlx::query("INSERT INTO agw_team_alerts(bucket,threshold,observed) VALUES($1,$2,$3) ON CONFLICT DO NOTHING")
                    .bind(bucket).bind(threshold).bind(used).execute(&mut **tx).await?;
			}
		}
	}
	Ok(())
}

#[cfg(test)]
mod tests {
	use super::*;
	#[tokio::test]
	async fn calendar_boundary_and_duplicate_attempts() -> anyhow::Result<()> {
		let Ok(url) = std::env::var("AGW_TEST_POSTGRES_URL") else {
			return Ok(());
		};
		let pool = sqlx::postgres::PgPoolOptions::new()
			.max_connections(1)
			.connect(&url)
			.await?;
		let name = format!("budget_{}", uuid::Uuid::new_v4().simple());
		sqlx::raw_sql(sqlx::AssertSqlSafe(format!(
			"CREATE SCHEMA {name}; SET search_path TO {name}"
		)))
		.execute(&pool)
		.await?;
		sqlx::raw_sql(include_str!(
			"../config_store/fleet_migrations/0002_metering.sql"
		))
		.execute(&pool)
		.await?;
		sqlx::raw_sql(include_str!(
			"../config_store/fleet_migrations/0003_personal_budgets.sql"
		))
		.execute(&pool)
		.await?;
		let rules:Vec<TeamBudget>=serde_json::from_value(serde_json::json!(["UTC","Asia/Shanghai"].map(|zone| serde_json::json!({
            "name":zone,"subject":{"organization":"a"},"limit":{"unit":"Tokens","amount":20},"reserve":10,"timeZone":zone,"onBudgetExceeded":"Block"
        }))))?;
		let (tx, _rx) = mpsc::channel(1);
		let mut capture = Capture {
			slot: tx.try_reserve_owned().unwrap(),
			mcp: false,
			catalog: String::new(),
			_lease: None,
			event: Event {
				version: 1,
				id: "one".into(),
				gateway: "east".into(),
				started_ms: chrono::DateTime::parse_from_rfc3339("2026-02-28T16:00:00Z")?
					.timestamp_millis(),
				completed_ms: 0,
				attribution: None,
				scope: Some(TenantScope {
					organization: "a".into(),
					workspace: "eng".into(),
					user: "member".into(),
				}),
				cost_center: "test".into(),
				allocation_bps: 10000,
				price_version: "v1".into(),
				attempts: vec![],
			},
		};
		let rules = rules.iter().collect::<Vec<_>>();
		for _ in 0..2 {
			assert!(admit(&pool, &capture.event, "a", &rules).await?);
			capture.attempt(
				0,
				None,
				None,
				Some(&crate::llm::LLMRequest::default()),
				None,
				true,
			);
		}
		let months: Vec<(String, i64)> =
			sqlx::query_as("SELECT period,reserved FROM agw_team_months ORDER BY period")
				.fetch_all(&pool)
				.await?;
		assert_eq!(months, vec![("2026-02".into(), 10), ("2026-03".into(), 10)]);
		assert_eq!(capture.event.attempts.len(), 1);
		// A failed batch must leave all files and reservations for replay.
		let spool = tempfile::tempdir()?;
		let path = spool.path();
		persist(path, &capture.event).await?;
		let mut invalid: Event = serde_json::from_value(serde_json::to_value(&capture.event)?)?;
		invalid.id = "bad".into();
		invalid.started_ms = i64::MAX;
		persist(path, &invalid).await?;
		let mut batch = vec![
			(capture.event, path.join("one.usage")),
			(invalid, path.join("bad.usage")),
		];
		assert!(deliver_batch(&pool, &mut batch).await.is_err());
		assert_eq!(
			sqlx::query_as::<_, (i64, i64)>("SELECT used,reserved FROM agw_team_months")
				.fetch_all(&pool)
				.await?,
			vec![(0, 10); 2]
		);
		assert_eq!(std::fs::read_dir(path)?.count(), 2);
		assert_eq!(
			sqlx::query_scalar::<_, i64>("SELECT count(*) FROM agw_usage_events")
				.fetch_one(&pool)
				.await?,
			0
		);
		fs::remove_file(path.join("bad.usage")).await?;
		drain(&pool, path).await?;
		persist(path, &batch[0].0).await?;
		drain(&pool, path).await?;
		assert_eq!(std::fs::read_dir(path)?.count(), 0);
		let months: Vec<(i64, i64, i64)> =
			sqlx::query_as("SELECT used,reserved,unknown FROM agw_team_months")
				.fetch_all(&pool)
				.await?;
		assert_eq!(months, vec![(10, 0, 1); 2]);
		sqlx::raw_sql(sqlx::AssertSqlSafe(format!("DROP SCHEMA {name} CASCADE")))
			.execute(&pool)
			.await?;
		Ok(())
	}
}
