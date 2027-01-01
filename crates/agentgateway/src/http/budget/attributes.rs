use std::collections::{BTreeMap, HashSet};

use ::cel::Value;
use anyhow::ensure;

use super::*;
use crate::cel::{Executor, Expression};
use crate::proxy::ProxyResponseReason;
use crate::telemetry::log::{LoggingFields, RequestLog};

#[path = "rls.rs"]
pub(crate) mod rls;

#[apply(schema_de!)]
#[derive(PartialEq)]
pub(crate) struct AttributeBudget {
	#[serde(default)]
	subject: BTreeMap<String, String>,
	#[serde(default)]
	#[cfg_attr(feature="schema", schemars(extend("default" = "Allow")))]
	on_unresolved_subject: UnresolvedSubjectAction,
	name: String,
	pub(super) limit: BudgetLimit,
	#[serde(default)]
	window: Option<BudgetWindow>,
	on_budget_exceeded: BudgetExceededAction,
	#[serde(default, skip_serializing_if = "Vec::is_empty")]
	notifications: Vec<BudgetNotification>,
}

#[apply(schema_de!)]
#[derive(Default, Copy, PartialEq)]
pub(crate) enum UnresolvedSubjectAction {
	#[default]
	#[serde(rename = "Allow")]
	Allow,
	#[serde(rename = "Block")]
	Block,
}

#[apply(schema_de!)]
#[derive(Default, Copy, PartialEq)]
pub(crate) enum LocalNoMatchingBudget {
	#[default]
	#[serde(rename = "Allow")]
	Allow,
	#[serde(rename = "Block")]
	Block,
}

#[derive(Debug, Default, Clone)]
pub(crate) struct AttributeBudgets {
	entries: Vec<AttributeBudget>,
	on_miss: Option<LocalNoMatchingBudget>,
	expressions: BTreeMap<String, Arc<Expression>>,
}

/// Prevalidated, target-scoped xDS snapshot. Keep subject values out of trace dumps.
#[derive(Debug, Clone, Default, Serialize)]
pub struct KubernetesBudgets {
	#[serde(skip)]
	rls: Option<rls::Binding>,
	#[serde(skip)]
	attributes: AttributeBudgets,
	#[serde(skip)]
	windows: BTreeMap<String, KubernetesWindow>,
	#[serde(skip)]
	dimensions: std::collections::BTreeSet<String>,
	pub(crate) disabled: bool,
	pub(crate) block_unmatched: bool,
}

impl KubernetesBudgets {
	// During a rolling restart, old and new pods see the same policies.
	// Each pod keeps using only the backend selected at startup.
	pub(crate) fn select_backend(
		spec: &mut crate::types::proto::agent::BudgetEnforcement,
		postgres: bool,
	) -> anyhow::Result<()> {
		// Reject stale single-backend updates from a previous controller
		// replica. An installed policy must never change the pod's backend.
		if spec.rls_unavailable {
			ensure!(
				spec.rollout
					&& spec.rls.is_none()
					&& !spec.disabled
					&& spec.entries.iter().all(|e| e.rls_domain.is_empty()),
				"invalid RLS unavailability marker"
			);
			if postgres {
				spec.rollout = false;
				spec.rls_unavailable = false;
			} else {
				*spec = Default::default();
				spec.disabled = true;
			}
			return Ok(());
		}
		if !spec.rollout {
			ensure!(
				spec.disabled || spec.rls.is_none() == postgres,
				"budget backend mismatch"
			);
			return Ok(());
		}
		ensure!(
			spec.rls.is_some(),
			"missing RLS endpoint during budget rollout"
		);
		spec.rollout = false;
		if postgres {
			spec.rls = None;
			for entry in &mut spec.entries {
				entry.rls_domain.clear();
			}
		} else {
			spec.block_unmatched = false;
			spec.entries.retain_mut(|entry| {
				entry.block_unresolved = false;
				!entry.rls_domain.is_empty()
			});
		}
		Ok(())
	}

	pub(crate) fn compile(
		snapshot: &crate::types::proto::agent::BudgetEnforcement,
	) -> anyhow::Result<Self> {
		ensure!(
			!snapshot.disabled || (snapshot.entries.is_empty() && !snapshot.block_unmatched),
			"disabled budget policy must be empty"
		);
		let mut out = Self {
			rls: rls::Binding::compile(snapshot)?,
			disabled: snapshot.disabled,
			block_unmatched: snapshot.block_unmatched,
			..Self::default()
		};
		for item in &snapshot.entries {
			let name = &item.name;
			ensure!(
				name.split('/').count() == 3 && name.split('/').all(|s| !s.is_empty()),
				"invalid qualified budget name"
			);
			let unit = BudgetLimitUnit::from_database(&item.limit_unit).context("invalid budget unit")?;
			let max = if unit == BudgetLimitUnit::Tokens {
				4_294_967_295
			} else {
				18_446_744_073_709
			};
			ensure!((1..=max).contains(&item.amount), "invalid budget amount");
			let action = match item.on_exceeded.as_str() {
				"Audit" => BudgetExceededAction::Audit,
				"Block" => BudgetExceededAction::Block,
				"Degrade" => {
					ensure!(
						!item.subject.contains_key("model") && !item.subject.contains_key("provider"),
						"Degrade needs pre-routing dimensions"
					);
					BudgetExceededAction::Degrade
				},
				_ => anyhow::bail!("invalid budget exceeded action"),
			};
			let window = KubernetesWindow::new(
				&item.window_unit,
				&item.alignment,
				item.time_zone.as_deref(),
			)?;
			ensure!(
				out.windows.insert(name.clone(), window).is_none(),
				"duplicate budget entry"
			);
			out.dimensions.extend(item.subject.keys().cloned());
			out.attributes.entries.push(AttributeBudget {
				subject: item
					.subject
					.iter()
					.map(|(k, v)| (k.clone(), v.clone()))
					.collect(),
				name: name.clone(),
				on_unresolved_subject: if item.block_unresolved {
					UnresolvedSubjectAction::Block
				} else {
					UnresolvedSubjectAction::Allow
				},
				limit: BudgetLimit {
					unit,
					amount: BudgetAmount(Decimal::from(item.amount)),
				},
				window: None,
				on_budget_exceeded: action,
				notifications: Vec::new(),
			});
		}
		Ok(out)
	}

	// Several targets can discover the same resource. Charge an entry only once.
	pub(crate) fn include(&mut self, other: &Self) {
		// Never combine different storage backends during a rolling update.
		match (&mut self.rls, &other.rls) {
			(Some(left), Some(right)) => {
				if !left.include(right) {
					return;
				}
			},
			(None, None) => {},
			_ => return,
		}
		self.block_unmatched |= other.block_unmatched;
		self.dimensions.extend(other.dimensions.iter().cloned());
		for entry in &other.attributes.entries {
			if !self.windows.contains_key(&entry.name) {
				self
					.windows
					.insert(entry.name.clone(), other.windows[&entry.name].clone());
				self.attributes.entries.push(entry.clone());
			}
		}
	}
}

impl AttributeBudget {
	fn covers(&self, scope: &BTreeMap<String, String>) -> bool {
		self.subject.len() == scope.len()
			&& self
				.subject
				.iter()
				.all(|(k, want)| scope.get(k).is_some_and(|v| want == "*" || want == v))
	}

	fn budget(&self) -> Budget {
		Budget {
			name: self.name.clone(),
			limit: self.limit.clone(),
			window: self.window.clone(),
			on_budget_exceeded: self.on_budget_exceeded,
			notifications: self.notifications.clone(),
		}
	}
}

fn forbidden(message: &str, code: &str) -> ProxyError {
	let body = serde_json::json!({"error":{"message":message,"type":"permission_error","code":code}});
	let response = ::http::Response::builder()
		.status(403)
		.header("content-type", "application/json")
		.body(crate::http::Body::from(body.to_string()))
		.expect("static budget rejection response");
	ProxyError::direct_response_from(ProxyResponseReason::Authorization, response)
}

impl AttributeBudgets {
	pub(super) fn is_empty(&self) -> bool {
		self.entries.is_empty()
	}

	pub(crate) fn compile(
		entries: &[AttributeBudget],
		fields: &LoggingFields,
		database: bool,
		on_miss: Option<LocalNoMatchingBudget>,
	) -> anyhow::Result<Self> {
		ensure!(
			entries.is_empty() || database,
			"llm.budgets requires config.database to be configured"
		);
		let mut names = HashSet::new();
		let mut expressions = BTreeMap::new();
		for entry in entries {
			ensure!(!entry.name.is_empty(), "budget names must not be empty");
			ensure!(
				names.insert(&entry.name),
				"duplicate budget name {:?} in llm.budgets",
				entry.name
			);
			entry
				.budget()
				.validate()
				.with_context(|| format!("llm.budgets[{}]", entry.name))?;
			for key in entry.subject.keys() {
				if matches!(key.as_str(), "model" | "provider") || expressions.contains_key(key) {
					continue;
				}
				let field = format!("agentgateway.{key}");
				let (_, expr) = fields
					.add
					.iter()
					.find(|(k, _)| k.as_ref() == field)
					.with_context(|| {
						format!(
							"llm.budgets[{}]: unknown standard attribute {key:?}",
							entry.name
						)
					})?;
				expressions.insert(key.clone(), expr.clone());
			}
		}
		Ok(Self {
			entries: entries.to_vec(),
			on_miss,
			expressions,
		})
	}

	fn matches(
		&self,
		native: Option<(&KubernetesBudgets, &LoggingFields)>,
		req: &crate::http::Request,
		model: &str,
		provider: &str,
	) -> Result<Vec<MatchedBudgets>, ()> {
		self.match_scopes(native, req, Some((model, provider)))
	}

	fn match_scopes(
		&self,
		native: Option<(&KubernetesBudgets, &LoggingFields)>,
		req: &crate::http::Request,
		route: Option<(&str, &str)>,
	) -> Result<Vec<MatchedBudgets>, ()> {
		self.resolve(native, req, route, |entry, scope| MatchedBudgets {
			entry_id: native.map(|(snapshot, _)| {
				let pattern =
					serde_json::to_string(&(&entry.name, &entry.subject)).expect("string subject");
				snapshot.windows[&entry.name].id(&pattern, entry.limit.unit)
			}),
			kubernetes_window: native.map(|(snapshot, _)| snapshot.windows[&entry.name].clone()),
			attribute: true,
			api_key: String::new(),
			api_key_id: serde_json::to_string(&(&entry.name, scope)).expect("string scope"),
			budgets: vec![entry.budget()],
		})
	}
	fn resolve<T>(
		&self,
		native: Option<(&KubernetesBudgets, &LoggingFields)>,
		req: &crate::http::Request,
		route: Option<(&str, &str)>,
		project: impl Fn(&AttributeBudget, &BTreeMap<&String, &str>) -> T,
	) -> Result<Vec<T>, ()> {
		let exec = Executor::new_request(req);
		let (model, provider) = route.unwrap_or_default();
		let mut values = BTreeMap::from([
			("model", Ok(model.to_owned())),
			("provider", Ok(provider.to_owned())),
		]);
		if native.is_some() {
			let original = req
				.extensions()
				.get::<crate::llm::model_router::OriginalModel>()
				.map_or(model, |m| m.0.as_str());
			values.insert("requestedModel", Ok(original.to_owned()));
		}
		let extra = native.into_iter().flat_map(|(snapshot, fields)| {
			fields.add.iter().filter_map(move |(key, expr)| {
				let key = key.strip_prefix("agentgateway.")?;
				(snapshot.dimensions.contains(key)
					&& !matches!(key, "model" | "provider" | "requestedModel"))
				.then_some((key, expr))
			})
		});
		for (key, expr) in self
			.expressions
			.iter()
			.map(|(k, e)| (k.as_str(), e))
			.chain(extra)
		{
			let result = exec
				.eval(expr)
				.map_err(|_| "evaluation_error")
				.and_then(|v| match v.always_materialize().as_ref() {
					Value::String(s) => Ok(s.to_string()),
					Value::Bytes(b) => std::str::from_utf8(b.as_ref())
						.map(str::to_owned)
						.map_err(|_| "invalid_utf8"),
					Value::Bool(b) => Ok(b.to_string()),
					Value::Int(n) => Ok(n.to_string()),
					Value::UInt(n) => Ok(n.to_string()),
					Value::Float(n) => Ok(n.to_string()),
					Value::Null => Err("null"),
					_ => Err("unsupported_type"),
				});
			values.insert(key, result);
		}
		let mut matched = vec![];
		let mut exact = HashSet::new();
		'entry: for entry in &self.entries {
			if route.is_none()
				&& (entry.subject.contains_key("model") || entry.subject.contains_key("provider"))
			{
				continue;
			}
			let mut scope = BTreeMap::new();
			let mut unresolved = None;
			for (key, want) in &entry.subject {
				match values
					.get(key.as_str())
					.unwrap_or(&Err("unknown_dimension"))
					.as_deref()
				{
					// In RLS only, unresolved wildcard dimensions share an
					// allowance. Empty strings are unset, never a real value.
					Err(_) | Ok("") if want == "*" && native.is_some_and(|(p, _)| p.rls.is_some()) => {
						scope.insert(key, "");
					},
					Err(reason) => unresolved = Some((key, *reason)),
					Ok("") => unresolved = Some((key, "empty")),
					Ok(actual) if want == "*" || actual == want => {
						scope.insert(key, actual);
					},
					Ok(_) => continue 'entry,
				}
			}
			if let Some((key, reason)) = unresolved {
				if matches!(entry.on_unresolved_subject, UnresolvedSubjectAction::Block) {
					tracing::warn!(target: "budget", budget = entry.name, dimension = key, reason, "budget subject dimension diagnostic");
					return Err(());
				}
				continue;
			}
			// Sorted keys plus JSON escaping make the id unambiguous even for arbitrary CEL strings.
			let wildcard = native.is_some() && entry.subject.values().any(|v| v == "*");
			if native.is_some() && !wildcard {
				exact.insert(entry.subject.keys().collect::<Vec<_>>());
			}
			matched.push((wildcard.then_some(&entry.subject), project(entry, &scope)));
		}
		Ok(
			matched
				.into_iter()
				.filter_map(|(wildcard, group)| {
					if wildcard.is_some_and(|s| exact.contains(&s.keys().collect::<Vec<_>>())) {
						None
					} else {
						Some(group)
					}
				})
				.collect(),
		)
	}
}

impl BudgetPolicy {
	// Read the same scopes as admission, without creating, charging, or
	// refreshing counters. Degrade is a single preference across all matches.
	pub(crate) fn prefers_cheaper(
		&self,
		policy: &KubernetesBudgets,
		fields: &LoggingFields,
		req: &crate::http::Request,
	) -> bool {
		if !self.xds_postgres
			|| policy.disabled
			|| policy.using_rls()
			|| !policy
				.attributes
				.entries
				.iter()
				.any(|e| e.on_budget_exceeded == BudgetExceededAction::Degrade)
		{
			return false;
		}
		let Ok(groups) = policy
			.attributes
			.match_scopes(Some((policy, fields)), req, None)
		else {
			return false;
		};
		let now = Utc::now();
		groups.iter().any(|g| {
			let budget = &g.budgets[0];
			budget.on_budget_exceeded == BudgetExceededAction::Degrade
				&& self.counters.get(&g.id(budget)).is_some_and(|counter| {
					counter.window_start <= now
						&& now < counter.window_end
						&& counter.amount >= budget.limit.amount.decimal()
				})
		})
	}

	// Wildcards produce one counter per resolved scope. Do not collapse
	// those independent limits or expose scope values through this list.
	pub(super) fn register_fixed(&self, attrs: &AttributeBudgets) -> anyhow::Result<()> {
		for entry in &attrs.entries {
			if entry.subject.values().any(|v| v == "*") {
				continue;
			}
			self.register_scope(&MatchedBudgets {
				entry_id: None,
				kubernetes_window: None,
				attribute: true,
				api_key: String::new(),
				api_key_id: serde_json::to_string(&(&entry.name, &entry.subject))?,
				budgets: vec![entry.budget()],
			})?;
		}
		Ok(())
	}

	// Counters outlive policies to preserve spend across restarts and temporary
	// withdrawals. Only report scopes still covered by a current xDS entry.
	pub(crate) fn append_native_status(
		&self,
		status: &mut BudgetStatusResponse,
		policies: &[Arc<KubernetesBudgets>],
	) {
		if !self.xds_postgres || policies.is_empty() {
			return;
		}
		let mut active = HashMap::new();
		for p in policies {
			for entry in &p.attributes.entries {
				active.insert(entry.name.as_str(), (entry, &p.windows[&entry.name]));
			}
		}
		let now =
			UnixDate::from_timestamp_millis(status.observed_at).expect("observed at is a UTC timestamp");
		let mut rows = vec![];
		for counter in self.counters.iter() {
			let Some(def) = counter.definition.as_ref() else {
				continue;
			};
			let Some(window) = def.kubernetes_window.as_ref() else {
				continue;
			};
			let Some(&(entry, current)) = active.get(def.budget.name.as_str()) else {
				continue;
			};
			if window != current || def.budget.limit.unit != entry.limit.unit {
				continue;
			}
			let Ok((_, scope)) =
				serde_json::from_str::<(String, BTreeMap<String, String>)>(&def.api_key_id)
			else {
				continue;
			};
			if !entry.covers(&scope) {
				continue;
			}
			// Limit and action may have changed without changing the counter identity.
			let row = Self::usage_snapshot(&counter, now, &entry.budget(), "");
			rows.push((counter.key().clone(), row));
		}
		rows.sort_by(|(a, x), (b, y)| (&x.name, a).cmp(&(&y.name, b)));
		status.budgets.extend(rows.into_iter().map(|(_, row)| row));
	}

	// Disk contents may be ahead of the last successfully applied revision.
	fn active_attribute(
		&self,
		resource: &serde_json::Value,
		exact: Option<&str>,
	) -> Option<AttributeBudget> {
		let mut entry: AttributeBudget = serde_json::from_value(resource.clone()).ok()?;
		if let Some(text) = exact {
			entry.limit.amount = BudgetAmount(Decimal::from_str_exact(text).ok()?);
		}
		self
			.attributes
			.read()
			.unwrap()
			.entries
			.contains(&entry)
			.then_some(entry)
	}

	pub(crate) fn attribute_status(
		&self,
		resource: &serde_json::Value,
		exact: Option<&str>,
	) -> Option<BudgetStatus> {
		let entry = self.active_attribute(resource, exact)?;
		if entry.subject.values().any(|v| v == "*") {
			return None;
		}
		let scope = serde_json::to_string(&(&entry.name, &entry.subject)).ok()?;
		let counter = self.counters.get(&attribute_id(&scope))?;
		let mut status = Self::snapshot(&counter, Utc::now())?;
		status.subject = Some(entry.subject);
		Some(status)
	}

	// Only expose verified local labels still covered by the current rule.
	pub(crate) fn wildcard_status(
		&self,
		resource: &serde_json::Value,
		exact: Option<&str>,
	) -> Vec<BudgetStatus> {
		let Some(entry) = self.active_attribute(resource, exact) else {
			return vec![];
		};
		let now = Utc::now();
		let mut rows = vec![];
		let budget = entry.budget();
		let duration = entry
			.window
			.as_ref()
			.map_or(UNBOUNDED_WINDOW, |w| w.rolling);
		for counter in self.counters.iter() {
			if !counter.key().starts_with("attribute:")
				|| Some(entry.limit.unit) != counter.unit
				|| duration != counter.rolling
			{
				continue;
			}
			let Some(label) = counter
				.definition
				.as_ref()
				.map(|d| d.api_key_id.as_str())
				.or(counter.stored_scope.as_deref())
			else {
				continue;
			};
			let Ok((name, subject)) = serde_json::from_str::<(String, BTreeMap<String, String>)>(label)
			else {
				continue;
			};
			if entry.name != name || !entry.covers(&subject) {
				continue;
			}
			let mut status = Self::usage_snapshot(&counter, now, &budget, "");
			status.subject = Some(subject);
			rows.push(status);
		}
		rows.sort_by(|a, b| a.subject.cmp(&b.subject));
		rows
	}

	pub(super) fn register_scope(&self, group: &MatchedBudgets) -> anyhow::Result<()> {
		let budget = &group.budgets[0];
		self.configure_counter(
			&group.id(budget),
			&BudgetDefinition {
				kubernetes_window: group.kubernetes_window.clone(),
				api_key_id: group.api_key_id.clone(),
				api_key: String::new(),
				budget: budget.clone(),
				legacy_id: None,
			},
			Utc::now(),
		)
	}

	#[allow(clippy::result_large_err)]
	pub(crate) fn apply_attributes(
		&self,
		native: Option<(
			&KubernetesBudgets,
			Arc<crate::telemetry::log::StandardAttributes>,
		)>,
		req: &crate::http::Request,
		model: &str,
		provider: &str,
		log: Option<&mut RequestLog>,
	) -> Result<(), ProxyError> {
		let current;
		let local;
		let attrs = if let Some((policy, _)) = &native {
			&policy.attributes
		} else {
			current = self.attributes.read().unwrap();
			local = log.as_deref().map_or_else(
				|| current.clone(),
				|l| l.cel.standard_attributes.budgets.clone(),
			);
			// A mapping-only change can use the original expressions. A rule
			// change must never reinstall obsolete limits into the active ledger.
			if !Arc::ptr_eq(&local, &current)
				&& (local.entries != current.entries || local.on_miss != current.on_miss)
			{
				return Err(ProxyError::MeteringUnavailable);
			}
			&local
		};
		if native.as_ref().is_some_and(|(p, _)| p.rls.is_some()) {
			return Ok(());
		}
		if native.is_some() && !self.xds_postgres {
			return Err(ProxyError::Processing(anyhow::anyhow!(
				"Postgres budget enforcement requires xDS budget database"
			)));
		}
		if native.is_none() && attrs.entries.is_empty() && attrs.on_miss.is_none() {
			return Ok(());
		}
		let log = log
			.context("missing budget settlement context")
			.map_err(ProxyError::Processing)?;
		let matches = attrs
			.matches(
				native.as_ref().map(|(p, fields)| (*p, &fields.fields)),
				req,
				model,
				provider,
			)
			.map_err(|()| {
				log.metrics.budget_unresolved_subject_rejections.inc();
				forbidden("unresolved budget subject", "unresolved_budget_subject")
			})?;
		if matches.is_empty() {
			let block = native.as_ref().map_or(
				matches!(attrs.on_miss, Some(LocalNoMatchingBudget::Block)),
				|(p, _)| p.block_unmatched,
			);
			let action = if block { "BLOCK" } else { "ALLOW" };
			if log.budget_no_match_action.replace(action).is_none() {
				log
					.metrics
					.budget_no_match_requests
					.get_or_create(&crate::telemetry::metrics::BudgetMiss { action })
					.inc();
			}
			return if block {
				Err(forbidden("no matching budget", "no_matching_budget"))
			} else {
				Ok(())
			};
		}
		for group in matches {
			self
				.register_scope(&group)
				.map_err(ProxyError::Processing)?;
			log.pending_budgets.push(group);
		}
		self.apply(log)
	}
}

#[cfg(test)]
pub(super) mod tests {
	use super::*;

	fn rules() -> AttributeBudgets {
		let entries = crate::serdes::yaml::from_str::<Vec<AttributeBudget>>(
			r#"
- name: global
  limit: {unit: Tokens, amount: 1}
  onBudgetExceeded: Audit
- name: team
  subject: {model: mini, team: "*", provider: openai}
  onUnresolvedSubject: Block
  limit: {unit: Tokens, amount: 1}
  onBudgetExceeded: Block
- name: personal
  subject: {user: "*"}
  limit: {unit: Tokens, amount: 10}
  onBudgetExceeded: Block
"#,
		)
		.unwrap();
		let raw =
			crate::serdes::yaml::from_str("team: 'request.headers[\"x-team\"]'\nuser: '42'").unwrap();
		let fields = crate::config::standard_attributes(Some(&raw)).unwrap();
		AttributeBudgets::compile(&entries, &fields, true, None).unwrap()
	}

	#[test]
	fn unresolved_subject_requires_all_other_dimensions_to_match() {
		let attrs = rules();
		let req = crate::http::Request::default();
		assert!(attrs.matches(None, &req, "mini", "openai").is_err());
		assert_eq!(
			attrs.matches(None, &req, "other", "openai").unwrap().len(),
			2
		);
		assert_eq!(attrs.matches(None, &req, "mini", "other").unwrap().len(), 2);
	}

	#[tokio::test]
	async fn matching_scopes_persist_without_leaking_into_key_status() {
		let pool =
			crate::database::DatabasePool::connect_with_max_connections("sqlite::memory:", Some(1))
				.await
				.unwrap();
		let attrs = rules();
		let scope = |team: &str| {
			let mut req = crate::http::Request::default();
			req.headers_mut().insert("x-team", team.parse().unwrap());
			attrs.matches(None, &req, "mini", "openai").unwrap()
		};
		let policy = Arc::new(BudgetPolicy::default());
		policy.initialize(pool.clone()).await.unwrap();
		let idle = Arc::new(BudgetPolicy::default());
		idle.initialize(pool.clone()).await.unwrap();
		*idle.attributes.write().unwrap() = Arc::new(attrs.clone());
		let long = scope(&"x".repeat(8000));
		assert!(long[1].id(&long[1].budgets[0]).len() < 100);
		let matched = scope("A");
		assert_eq!(matched.len(), 3);
		let mut usage = LLMContext::from(crate::llm::LLMRequest::default());
		usage.total_tokens = Some(2);
		for group in &matched {
			policy.register_scope(group).unwrap();
			assert!(policy.check(group, Utc::now()).unwrap().is_none());
			policy.settle(group, &usage);
		}
		policy.flush().await.unwrap();
		let global = serde_json::json!({"name":"global","limit":{"unit":"Tokens","amount":1},"onBudgetExceeded":"Audit"});
		assert!(idle.attribute_status(&global, None).is_none());
		idle.register_fixed(&attrs).unwrap();
		assert_eq!(
			idle.attribute_status(&global, None).unwrap().usage.used,
			"0"
		);
		idle.flush().await.unwrap();
		assert!(idle.attribute_status(&global, None).unwrap().usage.exceeded);
		let mut changed = global.clone();
		changed["limit"]["amount"] = serde_json::json!(100);
		assert!(idle.attribute_status(&changed, None).is_none());
		assert!(
			idle
				.attribute_status(&global, Some("1.000000001"))
				.is_none()
		);
		for team in ["A", "*"] {
			let value = serde_json::json!({"name":"team","subject":{"model":"mini","team":team,"provider":"openai"},"limit":{"unit":"Tokens","amount":1},"onBudgetExceeded":"Block"});
			assert!(idle.attribute_status(&value, None).is_none());
		}
		idle.register_scope(&matched[1]).unwrap();
		assert!(idle.check(&matched[1], Utc::now()).unwrap().is_some());
		let restarted = Arc::new(BudgetPolicy::default());
		restarted.initialize(pool).await.unwrap();
		for (i, group) in scope("A").iter().enumerate() {
			restarted.register_scope(group).unwrap();
			assert_eq!(restarted.check(group, Utc::now()).unwrap().is_some(), i == 1);
			assert_eq!(
				restarted
					.counters
					.get(&group.id(&group.budgets[0]))
					.unwrap()
					.amount,
				Decimal::from(2)
			);
		}
		for group in scope("B") {
			restarted.register_scope(&group).unwrap();
			assert!(restarted.check(&group, Utc::now()).unwrap().is_none());
		}
		assert!(restarted.status(None).unwrap().budgets.is_empty());
	}
	#[tokio::test]
	async fn reset_is_scoped_to_one_active_window() {
		let pool =
			crate::database::DatabasePool::connect_with_max_connections("sqlite::memory:", Some(1))
				.await
				.unwrap();
		check_scope_reset(pool.clone(), pool).await;
	}

	pub(in crate::http::budget) async fn check_scope_reset(
		pool: crate::database::DatabasePool,
		reader: crate::database::DatabasePool,
	) {
		let policy = Arc::new(BudgetPolicy::default());
		policy.initialize(pool.clone()).await.unwrap();
		let attrs = Arc::new(rules());
		*policy.attributes.write().unwrap() = attrs.clone();
		let mut usage = LLMContext::from(crate::llm::LLMRequest::default());
		usage.total_tokens = Some(110);
		for team in ["A", "B"] {
			let mut req = crate::http::Request::default();
			req.headers_mut().insert("x-team", team.parse().unwrap());
			let group = &attrs.matches(None, &req, "mini", "openai").unwrap()[1];
			policy.register_scope(group).unwrap();
			policy.settle(group, &usage);
		}
		policy.flush().await.unwrap();
		let writer = policy;
		let policy = Arc::new(BudgetPolicy::default());
		policy.initialize(reader).await.unwrap();
		*policy.attributes.write().unwrap() = attrs.clone();
		let value = serde_json::json!({"name":"team","subject":{"model":"mini","team":"*","provider":"openai"},"limit":{"unit":"Tokens","amount":1},"onBudgetExceeded":"Block","onUnresolvedSubject":"Block"});
		let statuses = || policy.wildcard_status(&value, None);
		let rows = statuses();
		assert_eq!(rows.len(), 2);
		let mut target = ResetScope {
			name: "team".into(),
			subject: rows[0].subject.clone().unwrap(),
			window_start: 1,
		};
		assert!(!policy.reset_scope(&target, &attrs).await.unwrap());
		target.window_start = rows[0].window.start;
		assert!(
			!policy
				.reset_scope(&target, &Arc::new(rules()))
				.await
				.unwrap()
		);
		assert_eq!(statuses()[0].usage.used, "110");
		assert!(policy.reset_scope(&target, &attrs).await.unwrap());
		policy.flush().await.unwrap();
		let rows = statuses();
		assert_eq!(rows[0].usage.used, "0");
		assert_eq!(rows[1].usage.used, "110");
		assert_eq!(rows[0].window.end, None);
		writer.flush().await.unwrap();
		assert_eq!(writer.wildcard_status(&value, None)[0].usage.used, "0");
	}
	#[test]
	fn kubernetes_budget_preference_is_read_only_and_pre_route() {
		use crate::llm::model_router::OriginalModel;
		use crate::types::proto::agent::{BudgetEnforcement, budget_enforcement::Entry};
		let fields = crate::config::standard_attributes(None).unwrap();
		let rule = |name: &str, key: &str, value: &str, action: &str| Entry {
			name: format!("ns/b/{name}"),
			subject: [(key.to_owned(), value.to_owned())].into(),
			amount: 5,
			limit_unit: "Tokens".into(),
			window_unit: "Day".into(),
			alignment: "Fixed".into(),
			on_exceeded: action.into(),
			block_unresolved: true,
			..Default::default()
		};
		let snapshot = |entries| {
			KubernetesBudgets::compile(&BudgetEnforcement {
				entries,
				..Default::default()
			})
		};
		for key in ["provider", "model"] {
			assert!(snapshot(vec![rule("invalid", key, "*", "Degrade")]).is_err());
		}
		let native = snapshot(vec![
			rule("a", "requestedModel", "smart", "Degrade"),
			rule("b", "requestedModel", "smart", "Degrade"),
			rule("c", "model", "premium", "Block"),
			rule("d", "provider", "openai", "Audit"),
		])
		.unwrap();
		let policy = BudgetPolicy::new(true);
		let mut req = crate::http::Request::default();
		req.extensions_mut().insert(OriginalModel("smart".into()));
		assert!(!policy.prefers_cheaper(&native, &fields, &req));
		assert!(policy.counters.is_empty());
		let groups = native
			.attributes
			.matches(Some((&native, &fields)), &req, "premium", "openai")
			.unwrap();
		assert_eq!(groups.len(), 4);
		let mut usage = LLMContext::from(crate::llm::LLMRequest::default());
		usage.total_tokens = Some(5);
		for g in &groups {
			policy.register_scope(g).unwrap();
			policy.settle(g, &usage);
		}
		assert!(policy.prefers_cheaper(&native, &fields, &req));
		assert_eq!(
			groups
				.iter()
				.filter(|g| policy.check(g, Utc::now()).unwrap().is_some())
				.count(),
			1
		);
		assert!(policy.counters.iter().all(|c| c.amount == Decimal::from(5)));
		req.extensions_mut().insert(OriginalModel("other".into()));
		assert!(!policy.prefers_cheaper(&native, &fields, &req));
		req.extensions_mut().insert(OriginalModel("smart".into()));
		for mut c in policy.counters.iter_mut() {
			c.window_end = Utc::now();
		}
		assert!(!policy.prefers_cheaper(&native, &fields, &req));
	}

	#[test]
	fn kubernetes_budget_traffic_identity() {
		use crate::http::{Request, apikey, basicauth, jwt};
		use crate::transport::tls::{IstioIdentity, TlsInfo};
		use crate::types::proto::agent::{BudgetEnforcement, budget_enforcement::Entry};
		use serde_json::json;

		// Exercise the shipped CEL expressions rather than copying their precedence here.
		let values: serde_json::Value = crate::serdes::yaml::from_str(include_str!(
			"../../../../../controller/install/helm/agentgateway-enterprise/values.yaml"
		))
		.unwrap();
		let dims = &values["budgetDimensions"]["config"];
		let mut raw = json!({});
		for section in ["hierarchy", "attributes"] {
			for d in dims[section].as_array().unwrap() {
				raw[d["id"].as_str().unwrap()] = d["expression"].clone();
			}
		}
		let fields =
			crate::config::standard_attributes(Some(&serde_json::from_value(raw).unwrap())).unwrap();
		let native = KubernetesBudgets::compile(&BudgetEnforcement {
			entries: ["user", "group", "virtualKey"]
				.into_iter()
				.map(|key| Entry {
					name: format!("team/limits/{key}"),
					subject: [(key.to_owned(), "*".into())].into(),
					amount: 10,
					limit_unit: "Tokens".into(),
					window_unit: "Day".into(),
					alignment: "Fixed".into(),
					on_exceeded: "Block".into(),
					..Default::default()
				})
				.collect(),
			..Default::default()
		})
		.unwrap();
		let identity = |req: &Request| {
			let scopes = native
				.attributes
				.resolve(Some((&native, &fields)), req, None, |_, scope| {
					let (key, value) = scope.first_key_value().unwrap();
					((*key).clone(), value.to_string())
				})
				.unwrap();
			scopes.into_iter().collect::<BTreeMap<_, _>>()
		};
		let mut req = Request::default();
		let set_route = |req: &mut Request, name: &str| {
			crate::cel::ProxyContext::mutate(req, |ctx| {
				ctx.route = Some(crate::cel::ProxyRouteContext {
					namespace: "prod".into(),
					name: name.to_owned().into(),
					kind: None,
					rule: None,
				});
			});
		};
		set_route(&mut req, "original");
		req.extensions_mut().insert(crate::ui::AdminListener);
		req
			.extensions_mut()
			.insert(crate::http::oidc::AuthenticatedSession {
				login_iat: None,
				can_logout: true,
			});
		req
			.headers_mut()
			.insert("x-user", "spoofed".parse().unwrap());
		req
			.headers_mut()
			.insert("authorization", "Bearer unverified".parse().unwrap());
		assert!(identity(&req).is_empty());
		let mut source: crate::cel::SourceContext = serde_json::from_value(json!({})).unwrap();
		source.tls_info = Some(TlsInfo {
			subject_cn: Some("peer".into()),
			..Default::default()
		});
		req.extensions_mut().insert(source.clone());
		assert_eq!(identity(&req)["user"], "peer");
		source.tls_info.as_mut().unwrap().identity = Some(IstioIdentity::new(
			"cluster.local".into(),
			"prod".into(),
			"chat".into(),
		));
		req.extensions_mut().insert(source);
		assert_eq!(identity(&req)["user"], "prod/chat");
		req.extensions_mut().insert(basicauth::Claims {
			username: "basic".into(),
		});
		assert_eq!(identity(&req)["user"], "basic");
		let claims = |data: serde_json::Value| jwt::Claims {
			inner: data.as_object().unwrap().clone(),
			jwt: "hidden-token".into(),
		};
		req.extensions_mut().insert(claims(
			json!({"email":"user@example.org","group":["a","b"]}),
		));
		assert_eq!(
			identity(&req),
			BTreeMap::from([("user".into(), "user@example.org".into())])
		);
		req.extensions_mut().insert(claims(
			json!({"sub":"jwt","email":"user@example.org","group":"jwt-group"}),
		));
		assert_eq!(identity(&req)["user"], "jwt");
		req.extensions_mut().insert(apikey::Claims {
			key: apikey::APIKey::new("hidden-key"),
			metadata: json!({"name":"legacy"}),
		});
		assert!(!identity(&req).contains_key("virtualKey"));
		let mut metadata = json!({"id":"key-id","group":"key-group"});
		for field in ["owner", "name", "user"] {
			metadata[field] = json!(field);
			req.extensions_mut().insert(apikey::Claims {
				key: apikey::APIKey::new("hidden-key"),
				metadata: metadata.clone(),
			});
			assert_eq!(
				identity(&req),
				BTreeMap::from([
					("user".into(), field.into()),
					("group".into(), "jwt-group".into()),
					("virtualKey".into(), "key-id".into())
				])
			);
		}
		req.extensions_mut().remove::<jwt::Claims>();
		let before = identity(&req);
		set_route(&mut req, "renamed");
		assert_eq!(identity(&req), before);
		assert_eq!(identity(&req)["group"], "key-group");
		assert_eq!(identity(&req)["user"], "user");
	}

	#[test]
	fn kubernetes_budget_layers_share_only_matching_counters() {
		use crate::types::proto::agent::{BudgetEnforcement, budget_enforcement::Entry};
		let raw = crate::serdes::yaml::from_str(
			r#"
user: 'request.headers["x-user"]'
team: 'request.headers["x-team"]'
"#,
		)
		.unwrap();
		let fields = crate::config::standard_attributes(Some(&raw)).unwrap();
		let entry = |name: &str, subject: &[(&str, &str)]| Entry {
			name: name.into(),
			subject: subject
				.iter()
				.map(|(k, v)| (k.to_string(), v.to_string()))
				.collect(),
			amount: 100,
			limit_unit: "Tokens".into(),
			window_unit: "Day".into(),
			alignment: "Fixed".into(),
			on_exceeded: "Block".into(),
			..Default::default()
		};
		let spec = BudgetEnforcement {
			entries: vec![
				entry("ops/limits/global", &[]),
				entry("ops/limits/team", &[("team", "eng")]),
				entry("ops/limits/default", &[("user", "*")]),
				entry("ops/limits/alice", &[("user", "alice")]),
				entry(
					"fin/limits/alice",
					&[("user", "alice"), ("team", "eng"), ("model", "mini")],
				),
				entry("fin/limits/model", &[("model", "large")]),
			],
			..Default::default()
		};
		let mut native = KubernetesBudgets::compile(&spec).unwrap();
		native.include(&native.clone());
		let matched = |user: &str, team: &str, model: &str| {
			let mut req = crate::http::Request::default();
			req.headers_mut().insert("x-user", user.parse().unwrap());
			req.headers_mut().insert("x-team", team.parse().unwrap());
			native
				.attributes
				.matches(Some((&native, &fields)), &req, model, "openai")
				.unwrap()
		};
		let alice = matched("alice", "eng", "mini");
		let names = |groups: &[MatchedBudgets]| {
			groups
				.iter()
				.map(|g| g.budgets[0].name.clone())
				.collect::<Vec<_>>()
		};
		assert_eq!(
			names(&alice),
			[
				"ops/limits/global",
				"ops/limits/team",
				"ops/limits/alice",
				"fin/limits/alice"
			]
		);
		assert_eq!(
			names(&matched("alice", "hr", "mini")),
			["ops/limits/global", "ops/limits/alice"]
		);
		assert_eq!(
			names(&matched("alice", "hr", "large")),
			["ops/limits/global", "ops/limits/alice", "fin/limits/model"]
		);
		let bob = matched("bob", "eng", "mini");
		let carol = matched("carol", "eng", "mini");
		assert_eq!(
			names(&bob),
			["ops/limits/global", "ops/limits/team", "ops/limits/default"]
		);
		assert_eq!(names(&bob), names(&carol));
		let policy = BudgetPolicy::new(true);
		let used = |g: &MatchedBudgets| policy.counters.get(&g.id(&g.budgets[0])).unwrap().amount;
		for g in alice.iter().chain(&bob).chain(&carol) {
			policy.register_scope(g).unwrap();
		}
		let mut usage = LLMContext::from(crate::llm::LLMRequest::default());
		for tokens in [None, Some(95), Some(10)] {
			usage.total_tokens = tokens;
			for g in &alice {
				assert!(policy.check(g, Utc::now()).unwrap().is_none());
				let receipt = policy.settle(g, &usage);
				assert_eq!(tokens.is_some(), receipt.is_some());
				if let Some(charge) = receipt {
					assert_eq!(charge.amount, tokens.unwrap().to_string());
					assert!(charge.end > charge.start);
					assert_eq!(charge.scope, charge.entry);
					assert!(!serde_json::to_string(&charge).unwrap().contains("alice"));
				}
			}
		}
		for g in &alice {
			assert_eq!(used(g), Decimal::from(105));
			assert!(policy.check(g, Utc::now()).unwrap().is_some());
		}
		assert_eq!(used(&bob[0]), Decimal::from(105));
		assert_eq!(used(&carol[1]), Decimal::from(105));
		assert_eq!(used(&bob[2]), Decimal::ZERO);
		let bob_charge = policy.settle(&bob[2], &usage).unwrap();
		assert_eq!(Some(&bob_charge.entry), carol[2].entry_id.as_ref());
		assert_ne!(bob_charge.scope, bob_charge.entry);
		assert_ne!(bob_charge.scope, carol[2].id(&carol[2].budgets[0]));
		assert_eq!(used(&bob[2]), Decimal::from(10));
		assert_eq!(used(&carol[2]), Decimal::ZERO);
		let status = |spec: &BudgetEnforcement| {
			let mut snapshot = policy.status(None).unwrap();
			assert!(snapshot.budgets.is_empty());
			let active = Arc::new(KubernetesBudgets::compile(spec).unwrap());
			policy.append_native_status(&mut snapshot, &[active.clone(), active]);
			snapshot.budgets
		};
		assert_eq!(status(&spec).len(), 6);
		let mut edited = spec.clone();
		edited.entries = vec![spec.entries[3].clone()];
		edited.entries[0].amount = 200;
		let rows = status(&edited);
		assert_eq!(rows.len(), 1);
		assert_eq!(rows[0].usage.remaining, "95");
		edited.entries[0]
			.subject
			.insert("user".into(), "eve".into());
		assert!(status(&edited).is_empty());
		edited.entries[0].subject = spec.entries[3].subject.clone();
		edited.entries[0].window_unit = "Month".into();
		assert!(status(&edited).is_empty());
	}
}
