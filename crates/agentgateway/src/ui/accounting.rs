//! Fixed-precision reporting and immutable monthly statements. The ledger is
//! separate from both the model price editor and software authorization.
use super::*;
use crate::metering::lock_period;
use rust_decimal::{Decimal, prelude::ToPrimitive};
use serde::Deserialize;
use serde_json::json;
use sqlx::{PgPool, Postgres, Row, Transaction};
use std::collections::BTreeMap;

fn bad(s: &str) -> ErrorResponse {
	ErrorResponse::Status(StatusCode::BAD_REQUEST, s.into())
}
fn denied() -> ErrorResponse {
	ErrorResponse::Status(StatusCode::FORBIDDEN, "Accounting access denied".into())
}
fn busy(_: sqlx::Error) -> ErrorResponse {
	ErrorResponse::Status(
		StatusCode::SERVICE_UNAVAILABLE,
		"Accounting store unavailable".into(),
	)
}
fn conflict() -> ErrorResponse {
	ErrorResponse::Status(
		StatusCode::CONFLICT,
		"Period closed or adjustment already recorded".into(),
	)
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct Filter {
	organization: String,
	period: String,
}

fn valid_month(s: &str) -> bool {
	s.len() == 7
		&& s.as_bytes()[4] == b'-'
		&& s
			.bytes()
			.enumerate()
			.all(|(i, c)| i == 4 || c.is_ascii_digit())
		&& !s.starts_with("0000")
		&& ("01"..="12").contains(&&s[5..])
}

fn authorize(app: &App, who: &access::Principal, q: &Filter) -> Result<PgPool, ErrorResponse> {
	if !who.platform_admin || app.state.metering.is_none() {
		return Err(denied());
	}
	if (!q.organization.is_empty() && !crate::rbac::valid(&q.organization)) || !valid_month(&q.period)
	{
		return Err(bad("Expected an organization and YYYY-MM period"));
	}
	let crate::database::DatabasePool::Postgres(pool) = app.config_resource_store()?.pool() else {
		return Err(denied());
	};
	Ok(pool)
}

fn dollars(n: i128) -> String {
	let sign = if n < 0 { "-" } else { "" };
	let n = n.unsigned_abs();
	format!("{sign}{}.{:09}", n / 1_000_000_000, n % 1_000_000_000)
}

#[derive(Default)]
struct Total {
	supplier: i128,
	allocation: i128,
	subscription: i128,
	tokens: i128,
	unknown: u64,
	tools: u64,
	items: u64,
}
impl Total {
	fn snapshot(&self) -> Value {
		json!({"supplier":dollars(self.supplier),"allocation":dollars(self.allocation),"subscription":dollars(self.subscription),
            "tokens":self.tokens.to_string(),"unknown":self.unknown,"tools":self.tools,"items":self.items})
	}
}

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Line {
	id: String,
	attempt: i32,
	gateway: String,
	#[serde(default, skip_serializing_if = "String::is_empty")]
	user: String,
	workspace: String,
	center: String,
	model: String,
	provider: String,
	kind: String,
	service_month: String,
	price_version: String,
	tokens: Option<i64>,
	cached: Option<i64>,
	supplier: Option<String>,
	allocation: Option<String>,
	subscription: Option<String>,
	interrupted: bool,
	streaming: bool,
	status: Option<i32>,
	reason: String,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Statement {
	organization: String,
	period: String,
	currency: String,
	closed_by: Option<String>,
	totals: Value,
	groups: BTreeMap<String, BTreeMap<String, Value>>,
	lines: Vec<Line>,
}

async fn report(
	tx: &mut Transaction<'_, Postgres>,
	q: &Filter,
) -> Result<Statement, ErrorResponse> {
	let saved: Option<String> =
		sqlx::query_scalar("SELECT snapshot FROM agw_statements WHERE organization=$1 AND period=$2")
			.bind(&q.organization)
			.bind(&q.period)
			.fetch_optional(&mut **tx)
			.await
			.map_err(busy)?;
	if let Some(saved) = saved {
		return Ok(serde_json::from_str(&saved).map_err(anyhow::Error::from)?);
	}
	let mut total = Total::default();
	let mut groups: BTreeMap<String, BTreeMap<String, Total>> = Default::default();
	let mut lines = Vec::new();
	let rows=sqlx::query("SELECT e.id,c.attempt,e.gateway,e.principal,e.workspace,e.cost_center,c.model,c.provider,c.kind,c.service_month,concat_ws('@',e.price_version,nullif(c.catalog,'')) price_version,
        c.tokens,c.cached_tokens,c.supplier_nanos,c.allocation_nanos,NULL::bigint subscription,c.interrupted,c.streaming,c.status,'' reason
        FROM agw_charges c JOIN agw_usage_events e ON e.id=c.event_id WHERE e.organization=$1 AND c.book_month=$2
        UNION ALL SELECT id,0,'','',workspace,cost_center,'','',category,period,'',NULL,NULL,
          CASE WHEN category='supplier' THEN amount_nanos END,CASE WHEN category='allocation' THEN amount_nanos END,
          CASE WHEN category='subscription' THEN amount_nanos END,false,false,NULL,reason
          FROM agw_adjustments WHERE organization=$1 AND period=$2 ORDER BY 1,2")
        .bind(&q.organization).bind(&q.period).fetch_all(&mut **tx).await.map_err(busy)?;
	for r in rows {
		let supplier: Option<i64> = r.get("supplier_nanos");
		let allocation: Option<i64> = r.get("allocation_nanos");
		let subscription: Option<i64> = r.get("subscription");
		let line = Line {
			id: r.get("id"),
			attempt: r.get("attempt"),
			gateway: r.get("gateway"),
			user: r.get("principal"),
			workspace: r.get("workspace"),
			center: r.get("cost_center"),
			model: r.get("model"),
			provider: r.get("provider"),
			kind: r.get("kind"),
			service_month: r.get("service_month"),
			price_version: r.get("price_version"),
			tokens: r.get("tokens"),
			cached: r.get("cached_tokens"),
			supplier: supplier.map(|v| dollars(v.into())),
			allocation: allocation.map(|v| dollars(v.into())),
			subscription: subscription.map(|v| dollars(v.into())),
			interrupted: r.get("interrupted"),
			streaming: r.get("streaming"),
			status: r.get("status"),
			reason: r.get("reason"),
		};
		let add = |t: &mut Total| {
			t.items += 1;
			t.tools += u64::from(line.kind == "mcp");
			t.tokens += i128::from(line.tokens.unwrap_or(0));
			t.unknown += u64::from(
				line.kind == "llm" && (line.tokens.is_none() || supplier.is_none() || allocation.is_none()),
			);
			t.supplier += i128::from(supplier.unwrap_or(0));
			t.allocation += i128::from(allocation.unwrap_or(0));
			t.subscription += i128::from(subscription.unwrap_or(0));
		};
		add(&mut total);
		for (dim, key) in [
			("model", &line.model),
			("workspace", &line.workspace),
			("user", &line.user),
			("costCenter", &line.center),
			("gateway", &line.gateway),
		] {
			add(
				groups
					.entry(dim.into())
					.or_default()
					.entry(key.clone())
					.or_default(),
			);
		}
		lines.push(line);
	}
	let groups = groups
		.into_iter()
		.map(|(dim, g)| (dim, g.into_iter().map(|(k, v)| (k, v.snapshot())).collect()))
		.collect();
	Ok(Statement {
		organization: q.organization.clone(),
		period: q.period.clone(),
		currency: "USD".into(),
		closed_by: None,
		totals: total.snapshot(),
		groups,
		lines,
	})
}

pub(super) async fn read(
	State(app): State<App>,
	who: Option<Extension<access::Principal>>,
	Query(q): Query<Filter>,
) -> Result<impl IntoResponse, ErrorResponse> {
	let Extension(who) = who.ok_or_else(denied)?;
	let pool = authorize(&app, &who, &q)?;
	let mut tx = pool
		.begin_with("BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY")
		.await
		.map_err(busy)?;
	let statement = report(&mut tx, &q).await?;
	let organizations:Vec<String>=sqlx::query_scalar("SELECT organization FROM agw_usage_events UNION SELECT organization FROM agw_statements UNION SELECT organization FROM agw_adjustments UNION SELECT organization FROM agw_team_months ORDER BY 1").fetch_all(&mut *tx).await.map_err(busy)?;
	let mut budgets = Vec::new();
	for row in sqlx::query("SELECT m.*,ARRAY(SELECT threshold FROM agw_team_alerts a WHERE a.bucket=m.id ORDER BY threshold) alerts
        FROM agw_team_months m WHERE organization=$1 AND period=$2 ORDER BY workspace,principal,name")
        .bind(&q.organization).bind(&q.period).fetch_all(&mut *tx).await.map_err(busy)?{
        let unit:&str=row.get("unit");
        let amount=|key:&str|{let n:i64=row.get(key);if unit=="USD"{dollars(n.into())}else{n.to_string()}};
        budgets.push(json!({"user":row.get::<String,_>("principal"),"name":row.get::<String,_>("name"),"workspace":row.get::<String,_>("workspace"),"unit":unit,
            "mode":row.get::<String,_>("mode"),"zone":row.get::<String,_>("zone"),"limit":amount("ceiling"),"used":amount("used"),"reserved":amount("reserved"),
            "overflow":amount("overflow"),"unknown":row.get::<i64,_>("unknown"),"alerts":row.get::<Vec<i16>,_>("alerts")}));
    }
	tx.commit().await.map_err(busy)?;
	Ok((
		[("cache-control", "no-store")],
		Json(json!({"statement":statement,"budgets":budgets,"organizations":organizations})),
	))
}

fn cell(value: &str) -> String {
	let escaped = value.replace('"', "\"\"");
	let guard = if value
		.trim_start_matches(|c: char| c.is_whitespace() || c.is_control() || c == '\u{feff}')
		.starts_with(['=', '+', '-', '@'])
		|| value.starts_with(['\t', '\r', '\n'])
	{
		"'"
	} else {
		""
	};
	format!("\"{guard}{escaped}\"")
}

fn csv(statement: &Statement) -> String {
	let mut text = String::from(
		"Organization,Period,Service month,Event,Attempt,Gateway,Workspace,User,Cost center,Kind,Provider,Model,Price version,Currency,Tokens,Cached,Provider cost,Internal allocation,Subscription,Interrupted,Reason\r\n",
	);
	for l in &statement.lines {
		let cells = [
			&statement.organization,
			&statement.period,
			&l.service_month,
			&l.id,
			&l.attempt.to_string(),
			&l.gateway,
			&l.workspace,
			&l.user,
			&l.center,
			&l.kind,
			&l.provider,
			&l.model,
			&l.price_version,
			&statement.currency,
			&l.tokens.map(|v| v.to_string()).unwrap_or_default(),
			&l.cached.map(|v| v.to_string()).unwrap_or_default(),
		];
		text.push_str(&cells.iter().map(|s| cell(s)).collect::<Vec<_>>().join(","));
		// These fixed-point strings come exclusively from dollars().
		for value in [&l.supplier, &l.allocation, &l.subscription] {
			text.push(',');
			text.push_str(value.as_deref().unwrap_or(""));
		}
		text.push_str(&format!(",{},{}\r\n", l.interrupted, cell(&l.reason)));
	}
	text
}

pub(super) async fn export(
	State(app): State<App>,
	who: Option<Extension<access::Principal>>,
	Query(q): Query<Filter>,
) -> Result<impl IntoResponse, ErrorResponse> {
	let Extension(who) = who.ok_or_else(denied)?;
	let pool = authorize(&app, &who, &q)?;
	audit::target("export", "statement", &q.period, &q.organization, "");
	let mut tx = pool
		.begin_with("BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY")
		.await
		.map_err(busy)?;
	let statement = report(&mut tx, &q).await?;
	tx.commit().await.map_err(busy)?;
	Ok((
		[
			("content-type", "text/csv; charset=utf-8"),
			("content-disposition", "attachment; filename=statement.csv"),
			("cache-control", "no-store"),
		],
		csv(&statement),
	))
}

#[derive(Deserialize)]
#[serde(tag = "action", rename_all = "camelCase", deny_unknown_fields)]
pub(super) enum Change {
	Close,
	Adjust {
		id: String,
		category: String,
		workspace: String,
		center: String,
		amount: String,
		reason: String,
	},
}

pub(super) async fn change(
	State(app): State<App>,
	who: Option<Extension<access::Principal>>,
	Query(q): Query<Filter>,
	headers: HeaderMap,
	Json(change): Json<Change>,
) -> Result<impl IntoResponse, ErrorResponse> {
	let Extension(who) = who.ok_or_else(denied)?;
	let pool = authorize(&app, &who, &q)?;
	app.ensure_writable()?;
	access::check_subject(&who, &headers)?;
	let actor = who.subject.as_deref().ok_or_else(denied)?;
	let mut tx = pool.begin().await.map_err(busy)?;
	lock_period(&mut tx, &q.organization).await?;
	let closed: bool = sqlx::query_scalar(
		"SELECT EXISTS(SELECT 1 FROM agw_statements WHERE organization=$1 AND period=$2)",
	)
	.bind(&q.organization)
	.bind(&q.period)
	.fetch_one(&mut *tx)
	.await
	.map_err(busy)?;
	if closed {
		return Err(conflict());
	}
	match change {
		Change::Close => {
			audit::target("close", "statement", &q.period, &q.organization, "");
			if q.period >= Utc::now().format("%Y-%m").to_string() {
				return Err(bad("Only completed UTC months can close"));
			}
			let mut snapshot = report(&mut tx, &q).await?;
			snapshot.closed_by = Some(actor.into());
			sqlx::query(
				"INSERT INTO agw_statements(organization,period,closed_by,snapshot) VALUES($1,$2,$3,$4)",
			)
			.bind(&q.organization)
			.bind(&q.period)
			.bind(actor)
			.bind(serde_json::to_string(&snapshot).map_err(anyhow::Error::from)?)
			.execute(&mut *tx)
			.await
			.map_err(busy)?;
		},
		Change::Adjust {
			id,
			category,
			workspace,
			center,
			amount,
			reason,
		} => {
			audit::target(
				"adjust",
				"statement",
				&q.period,
				&q.organization,
				&workspace,
			);
			if !matches!(
				category.as_str(),
				"allocation" | "supplier" | "subscription"
			) || uuid::Uuid::parse_str(&id).is_err()
				|| ![&workspace, &center, &reason]
					.into_iter()
					.all(|v| crate::rbac::valid(v))
			{
				return Err(bad("Invalid adjustment"));
			}
			audit::key_id(&id);
			let nanos = Decimal::from_str_exact(&amount)
				.ok()
				.filter(|v| v.normalize().scale() <= 9)
				.and_then(|v| v.checked_mul(Decimal::from(1_000_000_000))?.to_i64())
				.filter(|n| *n != 0)
				.ok_or_else(|| bad("Use a nonzero USD amount with up to nine decimal places"))?;
			let inserted=sqlx::query("INSERT INTO agw_adjustments(id,organization,workspace,period,cost_center,category,amount_nanos,reason,actor) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING")
                .bind(&id).bind(&q.organization).bind(workspace).bind(&q.period).bind(center).bind(category).bind(nanos).bind(reason).bind(actor).execute(&mut *tx).await.map_err(busy)?;
			if inserted.rows_affected() != 1 {
				return Err(conflict());
			}
		},
	}
	tx.commit().await.map_err(busy)?;
	audit::persistence("committed");
	Ok(Json(json!({"period":q.period})))
}

#[cfg(test)]
mod tests {
	use super::*;
	#[test]
	fn months_and_export_cells() {
		for s in [
			"0000-12",
			"2020-00",
			"2024- 1",
			"2024-13",
			"2024-01 ",
			"２０-01",
			"7-1",
		] {
			assert!(!valid_month(s), "{s}");
		}
		assert!(valid_month("2024-01") && valid_month("2024-12"));
		assert_eq!(dollars(-1), "-0.000000001");
		assert_eq!(cell(" =cmd"), "\"' =cmd\"");
		assert_eq!(cell("a\"b"), "\"a\"\"b\"");
	}
}
