//! Fleet configuration is projected alongside ordinary hybrid rows at the
//! same database generation. Neither a proposal nor its approval affects traffic.
use std::collections::HashSet;
use std::sync::Arc;

use crate::config_store::{self, ConfigResource, ConfigResourceKind as Kind, ConfigResourceStore};
use crate::database::DatabasePool;
use anyhow::{Context, ensure};
use chrono::Utc;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sqlx::{PgPool, Row};

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Fleet {
	/// DNS label identifying this PostgreSQL configuration store. FLEET_NAME overrides the file.
	#[serde(default)]
	pub name: String,
	/// DNS label shared by replicas of this deployment. FLEET_GATEWAY_NAME overrides the file.
	#[serde(default)]
	pub gateway: String,
}

fn label(name: &str) -> bool {
	!name.is_empty()
		&& name.len() <= 63
		&& !name.starts_with('-')
		&& !name.ends_with('-')
		&& name
			.bytes()
			.all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

pub(crate) fn settings(raw: Option<Fleet>) -> anyhow::Result<Option<Fleet>> {
	let name = std::env::var("FLEET_NAME").ok();
	let gateway = std::env::var("FLEET_GATEWAY_NAME").ok();
	if raw.is_none() && name.is_none() && gateway.is_none() {
		return Ok(None);
	}
	let mut fleet = raw.unwrap_or_default();
	if let Some(n) = name {
		fleet.name = n
	}
	if let Some(g) = gateway {
		fleet.gateway = g
	}
	ensure!(
		label(&fleet.name) && label(&fleet.gateway),
		"config.fleet.name and gateway must both be DNS-1123 labels"
	);
	Ok(Some(fleet))
}

pub(crate) fn traffic_base(source: &str) -> anyhow::Result<Value> {
	let mut doc: Value = crate::yaml::from_str(source)?;
	if let Some(cfg) = doc.get_mut("config").and_then(Value::as_object_mut) {
		cfg.remove("fleet");
		cfg.remove("ui");
	}
	// The private management listener may exist only on the UI deployment.
	if let Some(top) = doc.as_object_mut() {
		if let Some(ui) = top.remove("ui")
			&& ui.get("gateways").and_then(Value::as_str) == Some("management")
			&& let Some(gateways) = top.get_mut("gateways").and_then(Value::as_object_mut)
		{
			gateways.remove("management");
			if gateways.is_empty() {
				top.remove("gateways");
			}
		}
	}
	Ok(doc)
}

pub(crate) fn baseline(source: &str) -> anyhow::Result<String> {
	let mut doc = traffic_base(source)?;
	doc.sort_all_objects();
	Ok(hex::encode(crate::crypto::digest::sha256(
		&serde_json::to_vec(&doc)?,
	)))
}

#[derive(Debug, Clone, Deserialize, Serialize, PartialEq)]
#[serde(deny_unknown_fields)]
pub(crate) struct Entry {
	pub kind: Kind,
	#[serde(default, skip_serializing_if = "Option::is_none")]
	pub id: Option<String>,
	pub value: Value,
	pub scopes: Vec<String>,
}

impl Entry {
	pub fn targets(&self, gateway: &str) -> bool {
		self
			.scopes
			.iter()
			.any(|s| s.starts_with("fleet:") || s.strip_prefix("gateway:") == Some(gateway))
	}
	pub fn validate(&self, fleet: &Fleet, known: &HashSet<String>) -> anyhow::Result<()> {
		ensure!(
			!self.scopes.is_empty()
				&& self.scopes.iter().collect::<HashSet<_>>().len() == self.scopes.len(),
			"expected distinct scopes"
		);
		if self.scopes.len() > 1 {
			ensure!(
				matches!(
					self.kind,
					Kind::LlmProvider | Kind::LlmModel | Kind::LlmVirtualModel | Kind::McpTarget
				),
				"only one scope allowed for this kind"
			);
		}
		for target in &self.scopes {
			if target == &format!("fleet:{}", fleet.name) && self.scopes.len() == 1 {
				continue;
			}
			ensure!(
				target
					.strip_prefix("gateway:")
					.is_some_and(|name| known.contains(name)),
				"unknown gateway or fleet"
			);
		}
		self.prepare()?;
		Ok(())
	}
	fn prepare(&self) -> anyhow::Result<config_store::PreparedResource> {
		match self.kind {
			Kind::LlmPolicy | Kind::McpPolicy => {
				let id = self.id.clone().context("policy requires an id")?;
				ensure!(
					!matches!(id.as_str(), "apiKey" | "tenancy"),
					"directory policies are managed separately"
				);
				config_store::prepare_policy_upsert(self.kind, id, self.value.clone())
			},
			Kind::LlmModel
			| Kind::LlmProvider
			| Kind::LlmVirtualModel
			| Kind::McpTarget
			| Kind::TrafficGateway
			| Kind::TrafficRoute
			| Kind::TrafficTcpRoute => {
				ensure!(self.id.is_none(), "provide the resource name in value");
				config_store::prepare_resource(self.kind, self.value.clone())
			},
			_ => anyhow::bail!("unsupported fleet publication kind"),
		}
	}
}

pub(crate) fn project(
	rows: &[ConfigResource],
	entries: &[Entry],
	gateway: &str,
) -> anyhow::Result<Vec<ConfigResource>> {
	let mut used: HashSet<_> = rows.iter().map(|r| (r.kind, r.id.clone())).collect();
	let mut prepared = Vec::new();
	for e in entries.iter().filter(|e| e.targets(gateway)) {
		let r = e.prepare()?;
		ensure!(
			used.insert((r.kind, r.id.clone())),
			"duplicate {} on gateway {gateway}",
			r.kind
		);
		prepared.push(r);
	}
	config_store::apply_prepared_upsert(rows.to_vec(), &prepared)
}

pub(crate) async fn active(
	pool: &PgPool,
	generation: i64,
) -> anyhow::Result<(Option<String>, Vec<Entry>)> {
	let row=sqlx::query("SELECT f.active_id,r.config_json FROM agw_fleet f JOIN agw_config_meta m ON m.id=f.id LEFT JOIN agw_releases r ON f.active_id=r.id WHERE f.id=1 AND m.generation=$1")
        .bind(generation).fetch_one(pool).await?;
	let content: Option<String> = row.try_get("config_json")?;
	Ok((
		row.try_get("active_id")?,
		serde_json::from_str(content.as_deref().unwrap_or("[]"))?,
	))
}

pub(crate) async fn runtime(
	cfg: &crate::Config,
	source: &crate::ConfigSource,
	store: &ConfigResourceStore,
) -> anyhow::Result<(String, i64)> {
	let Some(fleet) = &cfg.fleet else {
		return config_store::materialize_hybrid_snapshot(source, store).await;
	};
	let DatabasePool::Postgres(pool) = store.pool() else {
		anyhow::bail!("fleet requires PostgreSQL")
	};
	let base = source.read_to_string().await?;
	let snap = store.snapshot(None).await?;
	// The head read also checks generation. A concurrent publish yields a
	// retryable sqlx::Error instead of applying a mixed snapshot.
	let (_, entries) = active(&pool, snap.generation).await?;
	let rows = project(&snap.resources, &entries, &fleet.gateway)?;
	Ok((
		config_store::materialize_runtime_config(&base, rows)?,
		snap.generation,
	))
}

pub(crate) async fn start(
	cfg: &Arc<crate::Config>,
	store: &ConfigResourceStore,
) -> anyhow::Result<()> {
	let DatabasePool::Postgres(pool) = store.pool() else {
		return Ok(());
	};
	if let Some(fleet) = &cfg.fleet {
		let issuer = &cfg
			.rbac
			.as_ref()
			.context("fleet requires management RBAC")?
			.issuer;
		let mut tx = pool.begin().await?;
		sqlx::query("SELECT generation FROM agw_config_meta WHERE id=1 FOR UPDATE")
			.fetch_one(&mut *tx)
			.await?;
		sqlx::query("INSERT INTO agw_fleet(id,name,issuer) VALUES(1,$1,$2) ON CONFLICT(id) DO NOTHING")
			.bind(&fleet.name)
			.bind(issuer)
			.execute(&mut *tx)
			.await?;
		tx.commit().await?;
	}
	let claimed: Option<(String, String)> =
		sqlx::query_as("SELECT name,issuer FROM agw_fleet WHERE id=1")
			.fetch_optional(&pool)
			.await?;
	if let Some((name, issuer)) = claimed {
		ensure!(
			cfg.fleet.as_ref().is_some_and(|f| f.name == name)
				&& cfg.rbac.as_ref().is_some_and(|r| r.issuer == issuer),
			"configuration store belongs to another fleet or issuer"
		);
	}
	let Some(fleet) = cfg.fleet.clone() else {
		return Ok(());
	};
	let source = cfg
		.xds
		.local_config
		.clone()
		.context("fleet requires a local configuration")?;
	let instance = uuid::Uuid::new_v4().to_string();
	let started = Utc::now().timestamp_millis();
	let weak = Arc::downgrade(cfg);
	tokio::spawn(async move {
		loop {
			let Some(config) = weak.upgrade() else { break };
			let (applied, failed) = {
				let state = config.config_reload_status.state.read().unwrap();
				(
					state.applied_database_generation,
					state.last_error.is_some(),
				)
			};
			let digest = source
				.read_to_string()
				.await
				.ok()
				.and_then(|s| baseline(&s).ok())
				.unwrap_or_default();
			let rejection = if digest.is_empty() {
				Some("Cannot parse gateway file")
			} else if failed {
				Some("Configuration rejected. See private gateway logs for details.")
			} else {
				None
			};
			if let Err(e)=sqlx::query("INSERT INTO agw_fleet_instances(id,gateway,started_ms,heartbeat_ms,baseline,version,applied,rejection)
                VALUES($1,$2,$3,(extract(epoch from clock_timestamp())*1000)::bigint,$4,$5,$6,$7)
                ON CONFLICT(id) DO UPDATE SET heartbeat_ms=excluded.heartbeat_ms,baseline=excluded.baseline,applied=excluded.applied,rejection=excluded.rejection")
                .bind(&instance).bind(&fleet.gateway).bind(started).bind(&digest).bind(agent_core::version::BuildInfo::new().version).bind(applied).bind(rejection)
                .execute(&pool).await {tracing::warn!(error=%e,"fleet heartbeat failed")}
			drop(config);
			tokio::time::sleep(std::time::Duration::from_secs(10)).await;
		}
	});
	Ok(())
}

#[cfg(test)]
mod tests {
	use super::*;
	use serde_json::json;

	#[test]
	fn deployment_identity_and_baseline() {
		for bad in ["", "foo-", "-prod", "ab.c", "A", "foo_bar", &"g".repeat(64)] {
			assert!(!label(bad));
		}
		assert!(label("blue-2"));
		let first =
			baseline("config: {fleet: {name: foo}, ui: {enabled: true}, key: '${REF}'}").unwrap();
		assert_eq!(
			first,
			baseline("config: {key: '${REF}', fleet: {name: bar}}").unwrap()
		);
		assert_ne!(first, baseline("config: {key: other}").unwrap());
	}

	#[test]
	fn identical_names_can_only_target_disjoint_sets() {
		let fleet = Fleet {
			name: "prod".into(),
			gateway: "a".into(),
		};
		let known = HashSet::from(["a".into(), "b".into()]);
		let model = |targets: Vec<&str>| Entry {
			kind: Kind::LlmModel,
			id: None,
			value: json!({"name":"model"}),
			scopes: targets.into_iter().map(String::from).collect(),
		};
		for targets in [
			vec![],
			vec!["other"],
			vec!["gateway:c"],
			vec!["fleet:prod", "gateway:a"],
			vec!["fleet:dev"],
			vec!["gateway:a", "gateway:a"],
		] {
			assert!(model(targets).validate(&fleet, &known).is_err());
		}
		let a = model(vec!["gateway:a"]);
		let b = model(vec!["gateway:b"]);
		let both = model(vec!["gateway:a", "gateway:b"]);
		both.validate(&fleet, &known).unwrap();
		assert_eq!(project(&[], &[a.clone(), b], "a").unwrap().len(), 1);
		assert!(project(&[], &[both, a], "a").is_err());
		let internal = Entry {
			kind: Kind::AccessDirectory,
			..model(vec!["fleet:prod"])
		};
		assert!(internal.validate(&fleet, &known).is_err());
	}
}
