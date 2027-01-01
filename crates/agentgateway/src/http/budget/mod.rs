use std::collections::HashMap;
use std::str::FromStr;
use std::sync::{Arc, OnceLock};
use std::time::Duration;

use anyhow::Context;
use chrono::{DurationRound, TimeDelta, Utc};
use dashmap::DashMap;
use dashmap::mapref::entry::Entry;
use rust_decimal::Decimal;
use serde::{Deserialize, Deserializer, Serialize, Serializer};

use crate::cel::LLMContext;
use crate::proxy::ProxyError;
use crate::{apply, schema_de, serde_dur};

pub(crate) mod amounts;
mod attributes;
pub use attributes::KubernetesBudgets;
pub(crate) use attributes::rls::Settlement as RlsSettlement;
pub(crate) use attributes::{AttributeBudget, AttributeBudgets, LocalNoMatchingBudget};
mod database;
pub mod extensions;
pub use extensions::{ExtensionRegistry, TemporaryExtension};
mod kubernetes;
pub use kubernetes::KubernetesWindow;
pub mod notifications;
pub use notifications::{
	BudgetNotification, NotificationChannel, NotificationChannelType, NotificationHeader,
	NotificationSecretRef, NotificationTracker,
};
mod reset;
pub(crate) use reset::ResetScope;
mod status;

pub use status::{
	BudgetStatus, BudgetStatusLimit, BudgetStatusResponse, BudgetStatusUsage, BudgetStatusWindow,
};

pub(crate) const NANODOLLARS_PER_USD: i64 = 1_000_000_000;
type UnixDate = chrono::DateTime<Utc>;

/// In-memory state for one budget. Database rows are preloaded at startup and configuration is
/// attached during policy registration, regardless of which happens first.
#[derive(Debug, Clone)]
struct BudgetCounter {
	stored_scope: Option<String>,
	definition: Option<BudgetDefinition>,
	amount: Decimal,
	pending: Decimal,
	unit: Option<BudgetLimitUnit>,
	/// [`UNBOUNDED_WINDOW`] for a budget without a window, whose usage never resets.
	rolling: Duration,
	window_start: UnixDate,
	window_end: UnixDate,
	updated_at: UnixDate,
}

impl BudgetCounter {
	fn configured(definition: &BudgetDefinition, now: UnixDate) -> anyhow::Result<Self> {
		let budget = &definition.budget;
		let (window_start, window_end) = if let Some(window) = &definition.kubernetes_window {
			window.bounds(now)?
		} else {
			let duration = budget
				.window
				.as_ref()
				.map_or(UNBOUNDED_WINDOW, |window| window.rolling);
			budget_window(now, duration)?
		};
		let rolling = (window_end - window_start).to_std()?;
		Ok(Self {
			definition: Some(definition.clone()),
			stored_scope: None,
			amount: Decimal::ZERO,
			pending: Decimal::ZERO,
			unit: Some(budget.limit.unit),
			rolling,
			window_start,
			window_end,
			updated_at: now,
		})
	}

	/// Attaches the latest definition and resets runtime state if its window or unit changed.
	fn configure(&mut self, definition: &BudgetDefinition, now: UnixDate) -> anyhow::Result<()> {
		let same_window = self.definition.as_ref().is_some_and(|d| {
			d.kubernetes_window == definition.kubernetes_window
				&& d.budget.window == definition.budget.window
		});
		if now >= self.window_end || self.unit != Some(definition.budget.limit.unit) || !same_window {
			let next = Self::configured(definition, now)?;
			// Only a preloaded row for this exact interval can be adopted.
			if self.unit != next.unit
				|| self.window_start != next.window_start
				|| self.window_end != next.window_end
			{
				*self = next;
				return Ok(());
			}
		}
		self.definition = Some(definition.clone());
		Ok(())
	}

	fn refresh(&mut self, now: UnixDate) {
		if now >= self.window_end
			&& let Some(definition) = &self.definition
		{
			*self = Self::configured(definition, now).expect("budget window was validated");
		}
	}
}

#[derive(Debug, Clone)]
struct PersistedBudgetUsage {
	scope: Option<String>,
	window_start: UnixDate,
	window_end: UnixDate,
	unit: Option<BudgetLimitUnit>,
	used_amount: i64,
	updated_at: UnixDate,
}

#[derive(Debug, Clone)]
struct PendingBudgetUsage {
	scope: Option<String>,
	budget_id: String,
	window_start: UnixDate,
	window_end: UnixDate,
	unit: BudgetLimitUnit,
	used_amount: i64,
	flushed: Decimal,
}

#[derive(Debug, Clone, PartialEq)]
struct BudgetDefinition {
	kubernetes_window: Option<KubernetesWindow>,
	api_key_id: String,
	api_key: String,
	budget: Budget,
	/// Previous stable id for budgets now keyed by credential digest; see
	/// [`BudgetPolicy::move_legacy_rows`].
	legacy_id: Option<String>,
}

/// A named budget attached to a standalone API key.
///
/// Usage is charged after an LLM response when the provider reports the tokens or cost required by
/// the configured unit. Requests with unavailable usage are logged but cannot be charged or blocked
/// retroactively.
#[apply(schema_de!)]
#[derive(PartialEq)]
pub struct Budget {
	/// Stable name for this budget within its owning API key.
	pub name: String,
	/// Maximum usage allowed during the window.
	pub limit: BudgetLimit,
	/// Rolling window over which usage will be accumulated. If unset, usage accumulates for the
	/// lifetime of the budget and is never reset.
	#[serde(default)]
	pub window: Option<BudgetWindow>,
	/// Action taken when the budget is exceeded.
	pub on_budget_exceeded: BudgetExceededAction,
	/// Optional threshold notifications triggered when usage reaches configured percentages.
	#[serde(default, skip_serializing_if = "Vec::is_empty")]
	pub notifications: Vec<BudgetNotification>,
}

impl Budget {
	pub(crate) fn validate(&self) -> anyhow::Result<()> {
		NotificationTracker::validate_notifications(&self.notifications)?;
		if let Some(window) = &self.window {
			let window_ms = window.rolling.as_millis();
			anyhow::ensure!(
				window_ms > 0,
				"budget rolling windows must be greater than zero"
			);
			anyhow::ensure!(
				window_ms <= i64::MAX as u128,
				"budget rolling window is too large"
			);
			budget_window(Utc::now(), window.rolling)?;
		}
		let amount = self.limit.amount.decimal().normalize();
		let multiplier = match self.limit.unit {
			BudgetLimitUnit::Usd => {
				anyhow::ensure!(
					amount.scale() <= 9,
					"USD budget limits support at most 9 fractional digits"
				);
				NANODOLLARS_PER_USD
			},
			BudgetLimitUnit::Tokens => {
				anyhow::ensure!(
					amount.fract().is_zero(),
					"token budget limits must be whole numbers"
				);
				1
			},
		};
		anyhow::ensure!(
			amount
				.checked_mul(Decimal::from(multiplier))
				.is_some_and(|n| n <= Decimal::from(i64::MAX)),
			"budget limit exceeds database integer range"
		);
		Ok(())
	}
}

#[apply(schema_de!)]
#[derive(PartialEq)]
pub struct BudgetLimit {
	pub unit: BudgetLimitUnit,
	pub amount: BudgetAmount,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub struct BudgetAmount(Decimal);

impl BudgetAmount {
	pub fn decimal(self) -> Decimal {
		self.0
	}
}

impl std::fmt::Display for BudgetAmount {
	fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
		self.0.fmt(f)
	}
}

impl<'de> Deserialize<'de> for BudgetAmount {
	fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
	where
		D: Deserializer<'de>,
	{
		let number = serde_json::Number::deserialize(deserializer)?;
		let text = number.to_string();
		let amount = if let Some((base, _)) = text.split_once(['e', 'E']) {
			Decimal::from_str_exact(base).map_err(serde::de::Error::custom)?;
			Decimal::from_scientific(&text).map_err(serde::de::Error::custom)?
		} else {
			Decimal::from_str(&text).map_err(serde::de::Error::custom)?
		};
		if amount < Decimal::ZERO {
			return Err(serde::de::Error::custom(
				"budget amount must not be negative",
			));
		}
		Ok(Self(amount))
	}
}

impl Serialize for BudgetAmount {
	fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
	where
		S: Serializer,
	{
		serde_json::Number::from_str(&self.0.normalize().to_string())
			.map_err(serde::ser::Error::custom)?
			.serialize(serializer)
	}
}

#[cfg(feature = "schema")]
impl schemars::JsonSchema for BudgetAmount {
	fn schema_name() -> std::borrow::Cow<'static, str> {
		"BudgetAmount".into()
	}

	fn json_schema(schema_gen: &mut schemars::SchemaGenerator) -> schemars::Schema {
		<f64 as schemars::JsonSchema>::json_schema(schema_gen)
	}
}

#[apply(schema_de!)]
#[derive(Copy, Eq, PartialEq, Hash)]
pub enum BudgetLimitUnit {
	#[serde(rename = "USD")]
	Usd,
	#[serde(rename = "Tokens")]
	Tokens,
}

impl BudgetLimitUnit {
	pub fn as_str(&self) -> &'static str {
		match self {
			Self::Usd => "USD",
			Self::Tokens => "Tokens",
		}
	}

	fn from_database(value: &str) -> Option<Self> {
		match value {
			"USD" => Some(Self::Usd),
			"Tokens" => Some(Self::Tokens),
			_ => None,
		}
	}
}

#[apply(schema_de!)]
#[derive(PartialEq)]
pub struct BudgetWindow {
	/// Duration of the fixed usage window, for example `1h`, `24h`, or `30d`.
	/// Windows are aligned to the Unix epoch rather than starting with the first request: `1h`
	/// follows UTC clock hours, `24h` starts at midnight UTC, and `30d` uses consecutive 30-day
	/// periods rather than calendar months.
	#[serde(with = "serde_dur")]
	#[cfg_attr(feature = "schema", schemars(with = "String"))]
	pub rolling: Duration,
}

#[apply(schema_de!)]
#[derive(Copy, PartialEq)]
pub enum BudgetExceededAction {
	#[serde(skip)]
	Degrade,
	#[serde(rename = "Audit")]
	Audit,
	#[serde(rename = "Block")]
	Block,
}

impl BudgetExceededAction {
	pub fn as_str(&self) -> &'static str {
		match self {
			Self::Degrade => "Degrade",
			Self::Audit => "Audit",
			Self::Block => "Block",
		}
	}
}

#[derive(Debug, Clone)]
pub struct MatchedBudgets {
	// The same counter identity with wildcard placeholders left unresolved.
	pub(crate) entry_id: Option<String>,
	pub(crate) kubernetes_window: Option<KubernetesWindow>,
	pub(crate) attribute: bool,
	pub(crate) api_key: String,
	pub(crate) api_key_id: String,
	pub(crate) budgets: Vec<Budget>,
}

fn attribute_id(scope: &str) -> String {
	// A CEL value can exceed PostgreSQL's B-tree tuple limit.
	format!(
		"attribute:{}",
		hex::encode(crate::crypto::digest::sha256(scope.as_bytes()))
	)
}

impl MatchedBudgets {
	fn id(&self, budget: &Budget) -> String {
		if let Some(window) = &self.kubernetes_window {
			window.id(&self.api_key_id, budget.limit.unit)
		} else if self.attribute {
			attribute_id(&self.api_key_id)
		} else {
			budget_id(&self.api_key_id, budget)
		}
	}
}

#[derive(Debug, Clone, Default, serde::Serialize)]
pub struct BudgetPolicy {
	#[serde(skip)]
	xds_postgres: bool,
	#[serde(skip)]
	attributes: Arc<std::sync::RwLock<Arc<AttributeBudgets>>>,
	/// All known counters, including preloaded rows whose configuration has not been registered.
	#[serde(skip)]
	counters: Arc<DashMap<String, BudgetCounter>>,
	/// Shared database pool installed once during policy initialization.
	#[serde(skip)]
	database: Arc<OnceLock<crate::database::DatabasePool>>,
	/// Serializes periodic, shutdown, and manually requested flushes across policy clones.
	#[serde(skip)]
	flush_lock: Arc<tokio::sync::Mutex<database::FlushState>>,
	/// Definitions collected while a local configuration is being normalized. Registration policies
	/// share runtime counters with the process-wide policy but do not mutate them until reload succeeds.
	#[serde(skip)]
	registration: Option<Arc<PendingRegistration>>,
	/// Per-(budget, subject, window, threshold) notification state and delivery stats.
	#[serde(skip)]
	notifications: Arc<NotificationTracker>,
	/// Time-bounded per-subject temporary quota extensions.
	#[serde(skip)]
	extensions: Arc<ExtensionRegistry>,
}

impl BudgetPolicy {
	pub fn extensions(&self) -> &ExtensionRegistry {
		&self.extensions
	}

	pub fn notifications(&self) -> &NotificationTracker {
		&self.notifications
	}
}

#[derive(Debug, Default)]
struct PendingRegistration {
	keys: DashMap<String, BudgetDefinition>,
	legacy: DashMap<String, String>,
}

#[derive(Debug, Clone, Default)]
pub(crate) struct BudgetRegistration {
	keys: HashMap<String, BudgetDefinition>,
	pub(crate) attributes: Arc<AttributeBudgets>,
}

/// Deferred charge captured while applying the budget policy and settled once LLM response usage
/// and cost are available.
#[derive(Debug)]
pub struct BudgetSettlement {
	policy: BudgetPolicy,
	budgets: MatchedBudgets,
}

#[derive(Debug, thiserror::Error)]
#[error("Budget exceeded")]
pub struct BudgetExceeded {
	/// Seconds until all blocking budgets reset, or `None` if any never resets.
	pub retry_after: Option<u64>,
}

fn budget_id(api_key_id: &str, budget: &Budget) -> String {
	format!(
		"api-key:{}:{}:{}:{}",
		api_key_id.len(),
		api_key_id,
		budget.name.len(),
		budget.name
	)
}

/// Returns the half-open fixed window `[start, end)` containing `now`.
///
/// Windows are anchored at the Unix epoch and repeat at exact `rolling` intervals.
/// For example, a one-hour duration produces UTC clock-hour windows, while a 30-day duration
/// produces consecutive 30-day periods measured from 1970-01-01 rather than calendar months.
/// UTC and fixed durations deliberately avoid daylight-saving and other local-calendar behavior.
/// [`UNBOUNDED_WINDOW`] spans from the Unix epoch to the latest representable time.
pub(crate) fn budget_window(
	now: UnixDate,
	rolling: Duration,
) -> anyhow::Result<(UnixDate, UnixDate)> {
	let unbounded = rolling == UNBOUNDED_WINDOW;
	let rolling = TimeDelta::from_std(rolling).context("budget rolling window is too large")?;
	let start = if unbounded {
		UnixDate::UNIX_EPOCH
	} else {
		now
			.duration_trunc(rolling)
			.context("failed to align budget rolling window")?
	};
	let end = start
		.checked_add_signed(rolling)
		.context("budget rolling window is too large")?;
	Ok((start, end))
}

/// Window length of budgets that never reset. It is whole milliseconds so the window end
/// round-trips through the database unchanged.
const UNBOUNDED_WINDOW: Duration =
	Duration::from_millis(UnixDate::MAX_UTC.timestamp_millis() as u64);

impl BudgetPolicy {
	pub(crate) fn new(xds_postgres: bool) -> Self {
		Self {
			xds_postgres,
			..Self::default()
		}
	}

	/// Creates a policy used while normalizing a candidate local configuration. It shares the live
	/// counters and database handles, but records definitions separately until the candidate wins.
	pub(crate) fn registration_policy(&self) -> Self {
		Self {
			xds_postgres: self.xds_postgres,
			attributes: Default::default(),
			counters: self.counters.clone(),
			database: self.database.clone(),
			flush_lock: self.flush_lock.clone(),
			registration: Some(Arc::default()),
			notifications: self.notifications.clone(),
			extensions: self.extensions.clone(),
		}
	}

	pub(crate) fn registration(&self, attributes: Arc<AttributeBudgets>) -> BudgetRegistration {
		BudgetRegistration {
			attributes,
			keys: self
				.registration
				.as_ref()
				.expect("registration policy")
				.keys
				.iter()
				.map(|definition| (definition.key().clone(), definition.value().clone()))
				.collect(),
		}
	}

	/// Replaces the complete configured definition set after a local configuration reload succeeds.
	/// Counters without a definition are retained so persisted usage can be reattached later.
	pub(crate) fn apply_registration(&self, registration: BudgetRegistration) -> anyhow::Result<()> {
		let now = Utc::now();
		for (budget_id, definition) in &registration.keys {
			self.configure_counter(budget_id, definition, now)?;
		}
		for mut counter in self.counters.iter_mut() {
			if counter.key().starts_with("api-key:") && !registration.keys.contains_key(counter.key()) {
				counter.definition = None;
			}
		}
		{
			// Reconfiguring a shared scope and publishing its rules must not race admission.
			let mut current = self.attributes.write().unwrap();
			self.register_fixed(&registration.attributes)?;
			*current = registration.attributes;
		}
		// TODO: temporary migration from stable key ids.
		if self.database.get().is_some()
			&& registration
				.keys
				.values()
				.any(|definition| definition.legacy_id.is_some())
		{
			let policy = self.clone();
			tokio::spawn(async move {
				if let Err(err) = policy.move_legacy_rows().await {
					tracing::warn!(target: "budget", ?err, "failed to move stable-id budget usage");
				}
			});
		}
		Ok(())
	}

	/// Registers every configured API key budget in memory. A compatible preloaded database row is
	/// retained; otherwise the counter starts in the current epoch-aligned window.
	pub fn register(
		&self,
		users: &HashMap<crate::http::apikey::APIKeyHash, crate::http::apikey::APIKeyPolicy>,
		database_configured: bool,
	) -> anyhow::Result<()> {
		let now = Utc::now();
		let has_budgets = users.values().any(|policy| policy.budgets.is_some());
		anyhow::ensure!(
			!has_budgets || self.database.get().is_some() || database_configured,
			"API key budgets require config.database to be configured"
		);
		for (key_hash, policy) in users {
			let Some(budgets) = policy.budgets.as_ref() else {
				continue;
			};
			let id = policy.management_id(key_hash);
			for budget in &budgets.budgets {
				let budget_id = budgets.id(budget);
				let definition = BudgetDefinition {
					kubernetes_window: None,
					api_key_id: id.to_owned(),
					api_key: budgets.api_key.clone(),
					budget: budget.clone(),
					legacy_id: (id != key_hash.as_str()).then(|| self::budget_id(id, budget)),
				};
				if let Some(registration) = &self.registration {
					BudgetCounter::configured(&definition, now)?;
					// Independently compiled routes may share a key. Migrations must
					// be one-to-one across the entire candidate configuration.
					if let Some(old) = &definition.legacy_id {
						anyhow::ensure!(
							*registration
								.legacy
								.entry(old.clone())
								.or_insert_with(|| budget_id.clone())
								== budget_id,
							"ambiguous legacy API key budget mapping for {}",
							budget.name
						);
					}
					match registration.keys.entry(budget_id) {
						Entry::Vacant(entry) => {
							entry.insert(definition);
						},
						Entry::Occupied(entry) => anyhow::ensure!(
							entry.get() == &definition,
							"conflicting API key budget definitions for {}",
							budget.name
						),
					}
					continue;
				}
				self.configure_counter(&budget_id, &definition, now)?;
			}
		}
		Ok(())
	}

	/// Attaches a definition to its counter, creating the counter if needed.
	fn configure_counter(
		&self,
		budget_id: &str,
		definition: &BudgetDefinition,
		now: UnixDate,
	) -> anyhow::Result<()> {
		match self.counters.entry(budget_id.to_owned()) {
			Entry::Occupied(mut entry) => entry.get_mut().configure(definition, now)?,
			Entry::Vacant(entry) => {
				entry.insert(BudgetCounter::configured(definition, now)?);
			},
		}
		Ok(())
	}

	/// Refreshes each matched counter before a request and logs exceeded budgets.
	/// Only exhausted budgets configured to block contribute to the retry delay.
	fn check(
		&self,
		budgets: &MatchedBudgets,
		now: UnixDate,
	) -> anyhow::Result<Option<BudgetExceeded>> {
		let mut blocked: Option<BudgetExceeded> = None;
		for budget in &budgets.budgets {
			let budget_id = budgets.id(budget);
			let (used, window_end, rolling) = {
				let mut counter = self
					.counters
					.get_mut(&budget_id)
					.context("budget counter was not registered")?;
				counter.refresh(now);
				(counter.amount, counter.window_end, counter.rolling)
			};
			let base_limit = budget.limit.amount.decimal();
			let delta = self
				.extensions
				.effective_delta(&budget_id, budget.limit.unit, now);
			let effective_limit = base_limit + delta;
			let exceeded = used >= effective_limit;
			if exceeded {
				tracing::warn!(
					target: "budget",
					api_key = budgets.api_key,
					budget = budget.name,
					used = %used,
					limit_unit = budget.limit.unit.as_str(),
					limit_amount = %budget.limit.amount,
					exceeded,
					"API key budget exceeded"
				);
			} else {
				tracing::debug!(
					target: "budget",
					api_key = budgets.api_key,
					budget = budget.name,
					used = %used,
					limit_unit = budget.limit.unit.as_str(),
					limit_amount = %budget.limit.amount,
					exceeded,
					"API key budget checked"
				);
			}

			if exceeded && matches!(budget.on_budget_exceeded, BudgetExceededAction::Block) {
				// Retry-After is whole seconds, rounded up from the remaining window duration.
				let retry_after = (rolling != UNBOUNDED_WINDOW).then(|| {
					let remaining = (window_end - now).to_std().unwrap_or_default();
					remaining
						.as_secs()
						.saturating_add(u64::from(remaining.subsec_nanos() != 0))
				});
				let retry_after = match blocked {
					None => retry_after,
					// None means "never resets", so both budgets must have a delay to send Retry-After.
					Some(previous) => previous.retry_after.zip(retry_after).map(|(a, b)| a.max(b)),
				};
				blocked = Some(BudgetExceeded { retry_after });
			}
		}
		Ok(blocked)
	}

	#[allow(clippy::result_large_err)]
	pub(crate) fn apply(
		&self,
		log: &mut crate::telemetry::log::RequestLog,
	) -> Result<(), ProxyError> {
		for budgets in std::mem::take(&mut log.pending_budgets) {
			if let Some(exceeded) = self
				.check(&budgets, Utc::now())
				.map_err(ProxyError::Processing)?
			{
				return Err(ProxyError::BudgetExceeded(exceeded));
			}
			log.budget_settlements.push(BudgetSettlement {
				policy: self.clone(),
				budgets,
			});
		}
		Ok(())
	}

	/// Charges completed response cost or tokens to each in-memory counter and its pending database
	/// delta. A counter is advanced first if the request crossed a window boundary.
	fn settle(&self, budgets: &MatchedBudgets, response: &LLMContext) -> Option<Charge> {
		let mut charge = None;
		let now = Utc::now();
		for budget in &budgets.budgets {
			let charged = match budget.limit.unit {
				// A catalog hit can yield a zero-valued breakdown even when
				// the stream ended without any provider usage. Do not turn
				// that absence into a measured zero or advance updated_at.
				BudgetLimitUnit::Usd => response
					.cost
					.as_ref()
					.map(|cost| cost.total())
					.filter(|cost| {
						!cost.is_zero()
							|| response.provider_input_tokens.is_some()
							|| response.output_tokens.is_some()
					}),
				BudgetLimitUnit::Tokens => response.total_tokens.map(Decimal::from),
			};
			let Some(charged) = charged else {
				tracing::debug!(
					target: "budget",
					api_key = budgets.api_key,
					budget = budget.name,
					limit_unit = budget.limit.unit.as_str(),
					"API key budget could not be charged because usage was unavailable"
				);
				continue;
			};

			let budget_id = budgets.id(budget);
			let Some(mut counter) = self.counters.get_mut(&budget_id) else {
				tracing::warn!(target: "budget", "budget counter was not registered before settlement");
				continue;
			};
			// Local IDs identify the scope, not the unit or window. A response
			// initiated before an incompatible reload cannot charge its successor.
			if budgets.kubernetes_window.is_none()
				&& !counter.definition.as_ref().is_some_and(|d| {
					d.budget.limit.unit == budget.limit.unit && d.budget.window == budget.window
				}) {
				tracing::warn!(target: "budget", "skipping settlement for replaced budget unit or window");
				continue;
			}
			counter.refresh(now);
			counter.amount += charged;
			counter.pending += charged;
			counter.updated_at = now;
			let used = counter.amount;
			let window_start = counter.window_start;
			let window_end = counter.window_end;
			let start = window_start.timestamp_millis();
			let end = window_end.timestamp_millis();
			drop(counter);
			if !budget.notifications.is_empty() {
				let effective_limit = budget.limit.amount.decimal()
					+ self
						.extensions
						.effective_delta(&budget_id, budget.limit.unit, now);
				let subject_label = if budgets.api_key.is_empty() {
					budgets.api_key_id.as_str()
				} else {
					budgets.api_key.as_str()
				};
				let events = self.notifications.evaluate(
					&budget_id,
					&budget.name,
					subject_label,
					used,
					effective_limit,
					budget.limit.unit,
					window_start,
					window_end,
					now,
					&budget.notifications,
				);
				if !events.is_empty() {
					self
						.notifications
						.dispatch(events, Arc::new(notifications::allowed_notification_hosts()));
				}
			}
			// Native groups contain one entry. A retry by the telemetry exporter
			// replays the same event ID and must not increase reported usage.
			if let Some(entry) = &budgets.entry_id {
				charge = Some(Charge {
					event: uuid::Uuid::new_v4().to_string(),
					entry: entry.clone(),
					scope: budget_id,
					start,
					end,
					amount: charged.normalize().to_string(),
				});
			}

			tracing::debug!(
				target: "budget",
				api_key = budgets.api_key,
				budget = budget.name,
				charged = %charged,
				used = %used,
				limit_unit = budget.limit.unit.as_str(),
				limit_amount = %budget.limit.amount,
				"API key budget charged"
			);
		}
		charge
	}
}

// Only opaque IDs leave the proxy. Never record subject values or API keys.
#[derive(Serialize)]
pub(crate) struct Charge {
	event: String,
	entry: String,
	scope: String,
	start: i64,
	end: i64,
	amount: String,
}

impl BudgetSettlement {
	pub(crate) fn is_attribute(&self) -> bool {
		self.budgets.attribute
	}
	pub fn settle(self, response: &LLMContext) {
		let mut budgets = self.budgets;
		budgets.entry_id = None;
		let _ = self.policy.settle(&budgets, response);
	}
	pub(crate) fn record(self, response: &LLMContext) -> Option<Charge> {
		self.policy.settle(&self.budgets, response)
	}
}

#[cfg(test)]
#[path = "postgres_tests.rs"]
mod postgres_tests;

#[cfg(test)]
mod tests {
	use super::BudgetExceededAction::{Audit, Block};
	use super::*;

	fn definition(api_key: &str, budget: &Budget) -> BudgetDefinition {
		BudgetDefinition {
			kubernetes_window: None,
			api_key_id: api_key.to_owned(),
			api_key: api_key.to_owned(),
			budget: budget.clone(),
			legacy_id: None,
		}
	}

	#[rstest::rstest]
	#[case::hourly_then_daily(Some(1), Some(24), Block, Some(30_000))]
	#[case::daily_then_hourly(Some(24), Some(1), Block, Some(30_000))]
	#[case::hourly_then_lifetime(Some(1), None, Block, None)]
	#[case::lifetime_then_hourly(None, Some(1), Block, None)]
	#[case::hourly_then_audit_lifetime(Some(1), None, Audit, Some(1_200))]
	fn retry_after_for_exhausted_budgets(
		#[case] first_hours: Option<u64>,
		#[case] second_hours: Option<u64>,
		#[case] second_action: BudgetExceededAction,
		#[case] expected: Option<u64>,
	) {
		let now = "2026-01-01T15:40:00.250Z".parse::<UnixDate>().unwrap();
		let budget = |name: &str, hours: Option<u64>, action| Budget {
			name: name.to_owned(),
			limit: BudgetLimit {
				unit: BudgetLimitUnit::Tokens,
				amount: BudgetAmount(Decimal::ONE),
			},
			window: hours.map(|hours| BudgetWindow {
				rolling: Duration::from_hours(hours),
			}),
			on_budget_exceeded: action,
			notifications: Vec::new(),
		};
		let budgets = MatchedBudgets {
			api_key: "key".into(),
			api_key_id: "id".into(),
			attribute: false,
			entry_id: None,
			kubernetes_window: None,
			budgets: vec![
				budget("first", first_hours, Block),
				budget("second", second_hours, second_action),
			],
		};
		let policy = BudgetPolicy::default();
		for budget in &budgets.budgets {
			let mut counter =
				BudgetCounter::configured(&definition(&budgets.api_key, budget), now).unwrap();
			counter.amount = budget.limit.amount.decimal();
			policy
				.counters
				.insert(budget_id(&budgets.api_key_id, budget), counter);
		}

		let exceeded = policy.check(&budgets, now).unwrap().unwrap();
		assert_eq!(exceeded.retry_after, expected);
	}

	#[test]
	fn usage_on_completion_uses_current_window_and_distinguishes_unreported_cost() {
		let policy = BudgetPolicy::new(true);
		let group = MatchedBudgets {
			kubernetes_window: Some(KubernetesWindow::new("Day", "Fixed", None).unwrap()),
			entry_id: Some("team/limits/usd".into()),
			api_key_id: "scope".into(),
			api_key: String::new(),
			attribute: true,
			budgets: vec![
				serde_json::from_value(serde_json::json!({
						"name":"team/limits/usd","limit":{"unit":"USD","amount":1},"onBudgetExceeded":"Block"
				}))
				.unwrap(),
			],
		};
		policy.register_scope(&group).unwrap();
		let id = group.id(&group.budgets[0]);
		let mut usage = LLMContext::from(crate::llm::LLMRequest::default());
		usage.cost = Some(Default::default());
		assert!(policy.settle(&group, &usage).is_none());
		usage.provider_input_tokens = Some(5);
		assert_eq!(policy.settle(&group, &usage).unwrap().amount, "0");

		// Admission saw a previous window. Simulate crossing its boundary
		// while waiting for the provider without sleeping or changing clocks.
		assert!(policy.check(&group, Utc::now()).unwrap().is_none());
		let previous_end = {
			let mut counter = policy.counters.get_mut(&id).unwrap();
			counter.amount = Decimal::ONE;
			counter.pending = Decimal::ONE;
			counter.window_end = counter.window_start;
			counter.window_start -= chrono::Duration::days(1);
			counter.window_end.timestamp_millis()
		};
		usage.cost.as_mut().unwrap().input = Decimal::new(4, 2);
		let charge = policy.settle(&group, &usage).unwrap();
		assert_eq!(charge.amount, "0.04");
		assert!(charge.start >= previous_end);
		let counter = policy.counters.get(&id).unwrap();
		assert_eq!(counter.amount, Decimal::new(4, 2));
		assert_eq!(counter.pending, counter.amount);
	}

	#[test]
	fn budgets_require_a_database() {
		let keys: crate::http::apikey::LocalAPIKeys = serde_json::from_value(serde_json::json!({
			"keys": [{
				"key": "sk-budget",
				"metadata": {"name": "budgeted-key"},
				"budgets": [{
					"name": "tokens",
					"limit": {"unit": "Tokens", "amount": 40},
					"window": {"rolling": "1h"},
					"onBudgetExceeded": "Block"
				}]
			}]
		}))
		.unwrap();
		let authentication = keys.compile().unwrap();
		let err = BudgetPolicy::default()
			.register(&authentication.users, false)
			.unwrap_err();
		assert_eq!(
			err.to_string(),
			"API key budgets require config.database to be configured"
		);
	}

	#[test]
	fn rotating_the_credential_starts_a_new_per_key_counter() {
		let budget_id_for = |key: &str, metadata: serde_json::Value| {
			let keys: crate::http::apikey::LocalAPIKeys = serde_json::from_value(serde_json::json!({
				"keys": [{
					"key": key,
					"metadata": metadata,
					"budgets": [{
						"name": "daily",
						"limit": {"unit": "USD", "amount": 10},
						"onBudgetExceeded": "Block"
					}]
				}]
			}))
			.unwrap();
			let authentication = keys.compile().unwrap();
			let budgets = authentication
				.users
				.values()
				.next()
				.unwrap()
				.budgets
				.clone()
				.unwrap();
			budget_id(&budgets.api_key_id, &budgets.budgets[0])
		};
		let with_id = serde_json::json!({"name": "team", "agentgateway.dev/id": "key-id"});
		assert_ne!(
			budget_id_for("sk-old", with_id.clone()),
			budget_id_for("sk-new", with_id)
		);
		let without_id = serde_json::json!({"name": "team"});
		assert_ne!(
			budget_id_for("sk-old", without_id.clone()),
			budget_id_for("sk-new", without_id)
		);
	}

	#[test]
	fn cross_route_budget_mappings_must_be_unambiguous() {
		let policy = BudgetPolicy::default().registration_policy();
		let register = |key: &str, id: &str, unit: &str| {
			let keys: crate::http::apikey::LocalAPIKeys = serde_json::from_value(serde_json::json!({
				"keys": [{"key":key, "metadata":{"name":"client","agentgateway.dev/id":id},
					"budgets":[{"name":"daily", "limit":{"unit":unit,"amount":10},"onBudgetExceeded":"Block"}]}]
			}))
			.unwrap();
			policy.register(&keys.compile().unwrap().users, true)
		};
		register("first", "a", "Tokens").unwrap();
		register("first", "a", "Tokens").unwrap();
		assert!(register("first", "a", "USD").is_err());
		assert!(register("second", "a", "Tokens").is_err());
		assert!(register("first", "b", "Tokens").is_err());
		assert_eq!(policy.registration(Default::default()).keys.len(), 1);
	}

	#[test]
	fn registration_replaces_definitions_only_when_applied() {
		let current: crate::http::apikey::LocalAPIKeys = serde_json::from_value(serde_json::json!({
			"keys": [{
				"key": "sk-budget",
				"metadata": {"name": "budgeted-key"},
				"budgets": [{
					"name": "old",
					"limit": {"unit": "Tokens", "amount": 40},
					"window": {"rolling": "1h"},
					"onBudgetExceeded": "Block"
				}]
			}]
		}))
		.unwrap();
		let replacement: crate::http::apikey::LocalAPIKeys =
			serde_json::from_value(serde_json::json!({
				"keys": [{
					"key": "sk-budget",
					"metadata": {"name": "budgeted-key"},
					"budgets": [{
						"name": "new",
						"limit": {"unit": "Tokens", "amount": 80},
						"window": {"rolling": "1h"},
						"onBudgetExceeded": "Audit"
					}]
				}]
			}))
			.unwrap();
		let policy = BudgetPolicy::default();
		policy
			.register(&current.compile().unwrap().users, true)
			.unwrap();

		let candidate = policy.registration_policy();
		candidate
			.register(&replacement.compile().unwrap().users, true)
			.unwrap();
		assert_eq!(policy.status(None).unwrap().budgets[0].name, "old");

		policy
			.apply_registration(candidate.registration(Default::default()))
			.unwrap();
		let status = policy.status(None).unwrap();
		assert_eq!(status.budgets.len(), 1);
		assert_eq!(status.budgets[0].name, "new");
		assert_eq!(policy.counters.len(), 2);
	}

	#[tokio::test]
	async fn flushes_only_new_usage_with_atomic_increments() {
		let pool = sqlx::sqlite::SqlitePoolOptions::new()
			.max_connections(1)
			.connect("sqlite::memory:")
			.await
			.unwrap();
		sqlx::raw_sql(
			r#"
CREATE TABLE budget_usage (
    budget_id TEXT PRIMARY KEY,
    window_start INTEGER NOT NULL,
    window_end INTEGER NOT NULL,
    used_amount INTEGER NOT NULL DEFAULT 0 CHECK (used_amount >= 0),
    updated_at INTEGER NOT NULL
);
"#,
		)
		.execute(&pool)
		.await
		.unwrap();
		let first = Arc::new(BudgetPolicy::default());
		let second = Arc::new(BudgetPolicy::default());
		first
			.initialize(crate::database::DatabasePool::Sqlite(pool.clone()))
			.await
			.unwrap();
		second
			.initialize(crate::database::DatabasePool::Sqlite(pool.clone()))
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
			"INSERT INTO budget_usage (budget_id, window_start, window_end, unit, used_amount, updated_at) VALUES ('preloaded', ?, ?, 'Tokens', 9, ?), ('expired', 0, 1, 'Tokens', 8, 0)",
		)
		.bind(window_start.timestamp_millis())
		.bind(window_end.timestamp_millis())
		.bind(now.timestamp_millis())
		.execute(&pool)
		.await
		.unwrap();
		let preloaded = Arc::new(BudgetPolicy::default());
		preloaded.counters.insert(
			"preloaded".to_string(),
			BudgetCounter::configured(&definition("key", &budget), now).unwrap(),
		);
		preloaded
			.initialize(crate::database::DatabasePool::Sqlite(pool.clone()))
			.await
			.unwrap();
		assert_eq!(
			preloaded.counters.get("preloaded").unwrap().amount,
			Decimal::from(9),
		);
		let expired =
			sqlx::query_scalar::<_, i64>("SELECT COUNT(*) FROM budget_usage WHERE budget_id = 'expired'")
				.fetch_one(&pool)
				.await
				.unwrap();
		assert_eq!(expired, 0);
		first.counters.insert(
			"window".to_string(),
			BudgetCounter::configured(&definition("key", &budget), now).unwrap(),
		);
		second.counters.insert(
			"window".to_string(),
			BudgetCounter::configured(&definition("key", &budget), now).unwrap(),
		);
		assert_eq!(
			first.counters.get("window").unwrap().window_start,
			second.counters.get("window").unwrap().window_start,
		);

		{
			let mut counter = first.counters.get_mut("window").unwrap();
			counter.amount = Decimal::from(3);
			counter.pending = Decimal::from(3);
		}
		{
			let mut counter = second.counters.get_mut("window").unwrap();
			counter.amount = Decimal::from(4);
			counter.pending = Decimal::from(4);
		}

		first.flush().await.unwrap();
		second.flush().await.unwrap();
		first.flush().await.unwrap();
		assert_eq!(
			first.counters.get("window").unwrap().amount,
			Decimal::from(7),
		);

		let used = sqlx::query_scalar::<_, i64>(
			"SELECT used_amount FROM budget_usage WHERE budget_id = 'window'",
		)
		.fetch_one(&pool)
		.await
		.unwrap();
		assert_eq!(used, 7);

		let usd_budget = Budget {
			name: "expired-residue".to_string(),
			limit: BudgetLimit {
				unit: BudgetLimitUnit::Usd,
				amount: BudgetAmount(Decimal::ONE),
			},
			window: Some(BudgetWindow {
				rolling: Duration::from_secs(60 * 60),
			}),
			on_budget_exceeded: BudgetExceededAction::Block,
			notifications: Vec::new(),
		};
		let mut expired_residue =
			BudgetCounter::configured(&definition("key", &usd_budget), now).unwrap();
		expired_residue.amount = Decimal::new(1, 10);
		expired_residue.pending = Decimal::new(1, 10);
		expired_residue.window_start = UnixDate::from_timestamp_millis(0).unwrap();
		expired_residue.window_end = now - chrono::TimeDelta::milliseconds(1);
		first
			.counters
			.insert("expired-residue".to_string(), expired_residue);
		first.flush().await.unwrap();
		assert!(
			first
				.counters
				.get("expired-residue")
				.unwrap()
				.pending
				.is_zero()
		);
	}

	#[test]
	fn duplicate_key_ids_are_rejected_on_budgeted_keys() {
		let compile = |id: &str, second_budgets: serde_json::Value| {
			let keys: crate::http::apikey::LocalAPIKeys = serde_json::from_value(serde_json::json!({
				"keys": [{
					"key": "sk-first",
					"metadata": {"name": "first", "agentgateway.dev/id": id},
					"budgets": [{
						"name": "daily",
						"limit": {"unit": "Tokens", "amount": 10},
						"onBudgetExceeded": "Block"
					}]
				}, {
					"key": "sk-second",
					"metadata": {"name": "second", "agentgateway.dev/id": "shared"},
					"budgets": second_budgets
				}]
			}))
			.unwrap();
			keys.compile()
		};
		let err = compile(
			"shared",
			serde_json::json!([{
				"name": "daily",
				"limit": {"unit": "Tokens", "amount": 10},
				"onBudgetExceeded": "Block"
			}]),
		)
		.err()
		.unwrap();
		assert_eq!(
			err.to_string(),
			"duplicate agentgateway.dev/id \"shared\" on API keys with budgets"
		);
		assert!(compile("shared", serde_json::json!([])).is_ok());
		assert!(compile(&"a".repeat(64), serde_json::json!([])).is_err());
	}

	/// TODO: temporary migration from stable key ids, see `BudgetPolicy::move_legacy_rows`.
	#[tokio::test]
	async fn stable_key_usage_moves_to_the_credential() {
		let pool = sqlx::sqlite::SqlitePoolOptions::new()
			.max_connections(1)
			.connect("sqlite::memory:")
			.await
			.unwrap();
		let compile = |keys: serde_json::Value| {
			serde_json::from_value::<crate::http::apikey::LocalAPIKeys>(
				serde_json::json!({ "keys": keys }),
			)
			.unwrap()
			.compile()
			.unwrap()
		};
		let budget = serde_json::json!([{
			"name": "lifetime",
			"limit": {"unit": "Tokens", "amount": 100},
			"onBudgetExceeded": "Block"
		}]);
		let with_ids = compile(serde_json::json!([
			{"key": "sk-a", "metadata": {"name": "a", "agentgateway.dev/id": "a"}, "budgets": budget},
			{"key": "sk-b", "metadata": {"name": "b", "agentgateway.dev/id": "b"}, "budgets": budget},
			{"key": "sk-c", "metadata": {"name": "c", "agentgateway.dev/id": "c"}, "budgets": budget},
		]));
		let ids = |name: &str| {
			let (key_hash, budgets) = with_ids
				.users
				.iter()
				.find_map(|(key_hash, policy)| {
					Some((
						key_hash,
						policy.budgets.as_ref().filter(|b| b.api_key == name)?,
					))
				})
				.unwrap();
			(
				budget_id(name, &budgets.budgets[0]),
				budget_id(key_hash.as_str(), &budgets.budgets[0]),
			)
		};
		let (a_id, a_hash) = ids("a");
		let (_, b_hash) = ids("b");
		let (c_id, c_hash) = ids("c");

		// Preserve mixed historical rows without charging the same usage twice.
		Arc::new(BudgetPolicy::default())
			.initialize(crate::database::DatabasePool::Sqlite(pool.clone()))
			.await
			.unwrap();
		let (window_start, window_end) = budget_window(Utc::now(), UNBOUNDED_WINDOW).unwrap();
		// `c` was a USD budget before the upgrade, so its key-hash usage no longer counts.
		for (id, unit, used_amount) in [
			(&a_hash, "Tokens", 7),
			(&a_id, "Tokens", 1),
			(&b_hash, "Tokens", 5),
			(&c_id, "USD", 9),
			(&c_hash, "Tokens", 3),
		] {
			sqlx::query(
				"INSERT INTO budget_usage (budget_id, window_start, window_end, unit, used_amount, updated_at) VALUES (?, ?, ?, ?, ?, 0)",
			)
			.bind(id)
			.bind(window_start.timestamp_millis())
			.bind(window_end.timestamp_millis())
			.bind(unit)
			.bind(used_amount)
			.execute(&pool)
			.await
			.unwrap();
		}

		let policy = Arc::new(BudgetPolicy::default());
		policy
			.initialize(crate::database::DatabasePool::Sqlite(pool.clone()))
			.await
			.unwrap();
		policy.register(&with_ids.users, true).unwrap();
		policy.move_legacy_rows().await.unwrap();
		policy.move_legacy_rows().await.unwrap();

		let rows = sqlx::query_as::<_, (String, i64)>(
			"SELECT budget_id, used_amount FROM budget_usage ORDER BY budget_id",
		)
		.fetch_all(&pool)
		.await
		.unwrap();
		let mut expected = vec![(a_hash.clone(), 8), (c_hash, 3), (b_hash.clone(), 5)];
		expected.sort();
		assert_eq!(rows, expected);
		assert_eq!(
			policy.counters.get(&a_hash).unwrap().amount,
			Decimal::from(8)
		);
		assert_eq!(
			policy.status_for_key("a").unwrap().budgets[0].usage.used,
			"8"
		);
		assert!(!policy.counters.contains_key(&a_id));
		assert!(!policy.counters.contains_key(&c_id));
		let rotated = compile(serde_json::json!([
			{"key":"sk-replaced","metadata":{"name":"a","agentgateway.dev/id":"a"},"budgets":budget}
		]));
		let staged = policy.registration_policy();
		staged.register(&rotated.users, true).unwrap();
		policy
			.apply_registration(staged.registration(Default::default()))
			.unwrap();
		policy.move_legacy_rows().await.unwrap();
		assert_eq!(
			policy.status_for_key("a").unwrap().budgets[0].usage.used,
			"0"
		);
		assert_eq!(
			policy.counters.get(&a_hash).unwrap().amount,
			Decimal::from(8)
		);
	}

	#[tokio::test]
	async fn budgets_without_a_window_never_reset() {
		let pool = sqlx::sqlite::SqlitePoolOptions::new()
			.max_connections(1)
			.connect("sqlite::memory:")
			.await
			.unwrap();
		let keys: crate::http::apikey::LocalAPIKeys = serde_json::from_value(serde_json::json!({
			"keys": [{
				"key": "sk-budget",
				"metadata": {"name": "budgeted-key"},
				"budgets": [{
					"name": "lifetime",
					"limit": {"unit": "Tokens", "amount": 10},
					"onBudgetExceeded": "Block"
				}]
			}]
		}))
		.unwrap();
		let authentication = keys.compile().unwrap();
		let budgets = authentication
			.users
			.values()
			.find_map(|policy| policy.budgets.clone())
			.unwrap();
		let budget_id = budget_id(&budgets.api_key_id, &budgets.budgets[0]);
		let policy = Arc::new(BudgetPolicy::default());
		policy
			.initialize(crate::database::DatabasePool::Sqlite(pool.clone()))
			.await
			.unwrap();
		policy.register(&authentication.users, true).unwrap();
		{
			let mut counter = policy.counters.get_mut(&budget_id).unwrap();
			counter.amount = Decimal::from(10);
			counter.pending = Decimal::from(10);
		}
		policy.flush().await.unwrap();

		// A fresh process preloads the persisted lifetime usage.
		let restarted = Arc::new(BudgetPolicy::default());
		restarted
			.initialize(crate::database::DatabasePool::Sqlite(pool.clone()))
			.await
			.unwrap();
		restarted.register(&authentication.users, true).unwrap();
		assert_eq!(
			restarted.counters.get(&budget_id).unwrap().amount,
			Decimal::from(10)
		);

		// Switching to a rolling window replaces the lifetime row instead of being rejected as an
		// older window.
		let mut rolling = budgets.budgets[0].clone();
		rolling.window = Some(BudgetWindow {
			rolling: Duration::from_secs(60 * 60),
		});
		{
			let mut counter = restarted.counters.get_mut(&budget_id).unwrap();
			counter
				.configure(&definition(&budgets.api_key, &rolling), Utc::now())
				.unwrap();
			assert_eq!(counter.amount, Decimal::ZERO);
			counter.amount = Decimal::from(3);
			counter.pending = Decimal::from(3);
		}
		restarted.flush().await.unwrap();
		assert_eq!(
			restarted.counters.get(&budget_id).unwrap().amount,
			Decimal::from(3)
		);
	}

	/// A stored window, a later write for another window, and the row that must remain.
	pub(super) struct UpsertCase {
		pub name: &'static str,
		pub stored: (UnixDate, UnixDate),
		pub incoming: (UnixDate, UnixDate),
		pub want: ((UnixDate, UnixDate), i64),
	}

	pub(super) const UPSERT_STORED_AMOUNT: i64 = 100;
	pub(super) const UPSERT_INCOMING_AMOUNT: i64 = 7;

	/// Cases shared by the SQLite and Postgres upsert tests.
	pub(super) fn upsert_cases() -> Vec<UpsertCase> {
		const HOUR: Duration = Duration::from_secs(60 * 60);
		// 22:13:20 UTC, so the 1h window is [22:00, 23:00) and the 2h window is [22:00, 24:00).
		let now = UnixDate::from_timestamp(1_700_000_000, 0).unwrap();
		let window = |at: UnixDate, rolling: Duration| budget_window(at, rolling).unwrap();
		let hour = window(now, HOUR);
		let previous_hour = window(now - HOUR, HOUR);
		let next_hour = window(now + HOUR, HOUR);
		let two_hours = window(now, 2 * HOUR);
		let day = window(now, 24 * HOUR);
		let lifetime = window(now, UNBOUNDED_WINDOW);
		let case = |name, stored, incoming, want| UpsertCase {
			name,
			stored,
			incoming,
			want,
		};
		let kept = |stored| (stored, UPSERT_STORED_AMOUNT);
		let replaced = |incoming| (incoming, UPSERT_INCOMING_AMOUNT);
		vec![
			case(
				"same window adds usage",
				hour,
				hour,
				(hour, UPSERT_STORED_AMOUNT + UPSERT_INCOMING_AMOUNT),
			),
			case("next window replaces", hour, next_hour, replaced(next_hour)),
			case(
				"previous window is ignored",
				hour,
				previous_hour,
				kept(hour),
			),
			// The budget went from 1h to 2h windows, then a flush for the last 1h window landed late.
			case(
				"previous window of another length is ignored",
				two_hours,
				previous_hour,
				kept(two_hours),
			),
			case("shorter window replaces", day, hour, replaced(hour)),
			case("longer window replaces", hour, day, replaced(day)),
			case(
				"lifetime to rolling replaces",
				lifetime,
				hour,
				replaced(hour),
			),
			case(
				"rolling to lifetime replaces",
				hour,
				lifetime,
				replaced(lifetime),
			),
		]
	}

	/// Runs every [`upsert_cases`] case on `$pool`: writes the stored row, then the incoming one, both
	/// through the `$upsert` query, and checks the row `$select` reads back. This is a macro because
	/// sqlx queries are typed per database.
	macro_rules! assert_upsert_cases {
		($pool:expr, $upsert:expr, $select:literal) => {{
			use $crate::http::budget::tests::{
				UPSERT_INCOMING_AMOUNT, UPSERT_STORED_AMOUNT, upsert_cases,
			};
			let pool = $pool;
			for case in upsert_cases() {
				for (window, amount) in [
					(case.stored, UPSERT_STORED_AMOUNT),
					(case.incoming, UPSERT_INCOMING_AMOUNT),
				] {
					sqlx::query($upsert)
						.bind(case.name)
						.bind(window.0.timestamp_millis())
						.bind(window.1.timestamp_millis())
						.bind($crate::http::budget::BudgetLimitUnit::Tokens.as_str())
						.bind(amount)
						.bind(0_i64)
						.execute(pool)
						.await
						.unwrap();
				}
				let row: (i64, i64, i64) = sqlx::query_as($select)
					.bind(case.name)
					.fetch_one(pool)
					.await
					.unwrap();
				let ((start, end), amount) = case.want;
				assert_eq!(
					row,
					(start.timestamp_millis(), end.timestamp_millis(), amount),
					"{}",
					case.name
				);
			}
		}};
	}
	pub(super) use assert_upsert_cases;

	#[tokio::test]
	async fn sqlite_upsert_ignores_stale_windows_and_accepts_reconfigured_ones() {
		let pool = sqlx::sqlite::SqlitePoolOptions::new()
			.max_connections(1)
			.connect("sqlite::memory:")
			.await
			.unwrap();
		Arc::new(BudgetPolicy::default())
			.initialize(crate::database::DatabasePool::Sqlite(pool.clone()))
			.await
			.unwrap();

		assert_upsert_cases!(
			&pool,
			include_str!("sqlite_upsert.sql"),
			"SELECT window_start, window_end, used_amount FROM budget_usage WHERE budget_id = ?"
		);
	}
}
