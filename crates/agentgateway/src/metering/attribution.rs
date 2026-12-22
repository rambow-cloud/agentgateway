//! Optional directory attribution. It is intentionally evaluated after native
//! budget admission, and cannot affect authorization or standard attributes.
use super::Event;
use crate::{http::apikey::TenantScope, types::agent::RouteName};
use anyhow::ensure;
use serde::{Deserialize, Serialize};
use sqlx::{PgPool, postgres::PgPoolOptions, types::Json};
use std::time::Duration;

#[derive(Debug)]
pub(super) struct Lookup {
	cluster: String,
	pool: PgPool,
}

#[derive(Debug, Serialize, Deserialize)]
pub(super) struct Attribution {
	cluster: String,
	uid: Option<String>,
	assignment: Option<Assignment>,
}

#[derive(Debug, Serialize, Deserialize)]
struct Assignment {
	directory: String,
	revision: i64,
	organization: String,
	workspace: String,
	subject: Option<String>,
	dimension: String,
	version: i64,
}

impl Lookup {
	pub(super) async fn open(ledger: &PgPool) -> anyhow::Result<Option<Self>> {
		// Replaying a spool after opt-out still needs the original attribution.
		sqlx::query(
			"CREATE TABLE IF NOT EXISTS agw_usage_attributions (
			event_id text PRIMARY KEY REFERENCES agw_usage_events(id), snapshot jsonb NOT NULL)",
		)
		.execute(ledger)
		.await?;
		let url = std::env::var_os("AGW_DIRECTORY_LOOKUP_URL");
		let cluster = std::env::var_os("AGW_DIRECTORY_CLUSTER");
		if url.is_none() && cluster.is_none() {
			return Ok(None);
		}
		let (Some(url), Some(cluster)) = (
			url.as_ref().and_then(|v| v.to_str()),
			cluster.and_then(|v| v.into_string().ok()),
		) else {
			anyhow::bail!("directory lookup requires a URL and cluster name");
		};
		ensure!(
			!url.is_empty() && !cluster.is_empty() && cluster.len() <= 128,
			"invalid directory lookup configuration"
		);
		let pool = PgPoolOptions::new()
			.max_connections(8)
			.connect_lazy(url)
			.map_err(|_| anyhow::anyhow!("invalid directory lookup URL"))?;
		Ok(Some(Self { cluster, pool }))
	}

	pub(super) async fn apply(
		&self,
		event: &mut Event,
		route: Option<&RouteName>,
		uid: Option<&str>,
	) {
		let mut snapshot = Attribution {
			cluster: self.cluster.clone(),
			uid: uid.map(str::to_owned),
			assignment: None,
		};
		event.scope = None;
		event.cost_center = "unallocated".into();
		if let (Some(route), Some(uid)) = (
			route.filter(|r| r.kind.as_deref() == Some("HTTPRoute")),
			uid,
		) {
			let query = sqlx::query_scalar::<_,Option<Json<Assignment>>>(
				"SELECT agw_directory_resolve(current_schema(),$1,$2,'gateway.networking.k8s.io/v1','HTTPRoute',$3,$4)")
				.bind(&self.cluster).bind(uid).bind(route.namespace.as_str()).bind(route.name.as_str()).fetch_one(&self.pool);
			match tokio::time::timeout(Duration::from_millis(250), query).await {
				Ok(Ok(Some(Json(a)))) => {
					event.scope = Some(TenantScope {
						organization: a.organization.clone(),
						workspace: a.workspace.clone(),
						user: a.subject.clone().unwrap_or_default(),
					});
					event.cost_center = a.workspace.clone();
					snapshot.assignment = Some(a);
				},
				Ok(Ok(None)) => {},
				_ => tracing::warn!("usage directory lookup unavailable"),
			}
		}
		event.attribution = Some(Box::new(snapshot));
	}
}
