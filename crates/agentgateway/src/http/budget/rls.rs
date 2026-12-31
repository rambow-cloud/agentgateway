//! Legacy budget RLS. Only final response usage increments a counter.
use futures::stream::{self, StreamExt};
use rust_decimal::prelude::ToPrimitive;
use secrecy::{ExposeSecret, SecretString};
use tokio::sync::{OnceCell, Semaphore};
use tokio::time::timeout;

use super::*;
use crate::control::{self, AuthSource, GrpcChannel, RootCert};
use crate::http::remoteratelimit::proto::{
	RateLimitDescriptor, RateLimitRequest, rate_limit_descriptor::Entry, rate_limit_response::Code,
	rate_limit_service_client::RateLimitServiceClient,
};

#[derive(Debug, Clone)]
pub(super) struct Binding {
	target: Arc<Target>,
	grants: BTreeMap<String, Grant>,
}
#[derive(Debug, Clone)]
struct Grant {
	domain: SecretString,
	counter: Arc<Counter>,
}

// Changing the limit or action preserves the counter. Reusing a name
// for a different subject, window or unit must not redirect a debit.
#[derive(Debug, PartialEq)]
struct Counter {
	subject: BTreeMap<String, String>,
	window: String,
	unit: String,
}
#[derive(Debug)]
struct Target {
	address: String,
	ca: crate::Bytes,
	channel: OnceCell<GrpcChannel>,
}

impl Target {
	fn same_service(&self, other: &Target) -> bool {
		self.address == other.address && self.ca == other.ca
	}
}

impl Binding {
	pub(super) fn compile(
		snapshot: &crate::types::proto::agent::BudgetEnforcement,
	) -> anyhow::Result<Option<Self>> {
		let Some(service) = &snapshot.rls else {
			ensure!(
				snapshot.entries.iter().all(|e| e.rls_domain.is_empty()),
				"unexpected RLS domain"
			);
			return Ok(None);
		};
		let uri = service.address.parse::<::http::Uri>()?;
		ensure!(
			uri.scheme_str() == Some("https") && uri.host().is_some() && !service.ca_cert.is_empty(),
			"invalid RLS endpoint"
		);
		ensure!(
			!snapshot.block_unmatched
				&& snapshot.entries.iter().all(|e| !e.rls_domain.is_empty()
					&& !e.block_unresolved
					&& e.alignment == "Fixed"
					&& e.on_exceeded != "Degrade"),
			"unsupported RLS policy"
		);
		Ok(Some(Self {
			target: Arc::new(Target {
				address: service.address.clone(),
				ca: crate::Bytes::copy_from_slice(&service.ca_cert),
				channel: OnceCell::new(),
			}),
			grants: snapshot
				.entries
				.iter()
				.map(|e| {
					(
						e.name.clone(),
						Grant {
							domain: SecretString::from(e.rls_domain.clone()),
							counter: Arc::new(Counter {
								subject: e.subject.clone().into_iter().collect(),
								window: e.window_unit.clone(),
								unit: e.limit_unit.clone(),
							}),
						},
					)
				})
				.collect(),
		}))
	}
	pub(super) fn include(&mut self, other: &Self) -> bool {
		if !self.target.same_service(&other.target) {
			return false;
		}
		for (name, grant) in &other.grants {
			self.grants
				.entry(name.clone())
				.or_insert_with(|| grant.clone());
		}
		true
	}
}

struct Rule {
	counter: Arc<Counter>,
	name: String,
	limit: BudgetLimit,
	action: BudgetExceededAction,
	descriptor: RateLimitDescriptor,
}

impl Rule {
	fn new(binding: &Binding, entry: &AttributeBudget, scope: &BTreeMap<&String, &str>) -> Self {
		let mut entries = vec![Entry {
			key: match entry.limit.unit {
				BudgetLimitUnit::Tokens => "agw_budget_tokens",
				BudgetLimitUnit::Usd => "agw_budget_usd",
			}
			.into(),
			value: entry.name.rsplit('/').next().unwrap_or_default().to_owned(),
		}];
		entries.extend(scope.iter().map(|(key, value)| Entry {
			key: key.to_string(),
			value: hex::encode(crate::crypto::digest::sha256(value.as_bytes())),
		}));
		Self {
			counter: binding.grants[&entry.name].counter.clone(),
			name: entry.name.clone(),
			limit: entry.limit.clone(),
			action: entry.on_budget_exceeded,
			descriptor: RateLimitDescriptor {
				entries,
				limit: None,
				hits_addend: Some(0),
			},
		}
	}

	fn debit(&self, response: &LLMContext) -> Option<u64> {
		match self.limit.unit {
			BudgetLimitUnit::Tokens => response.total_tokens,
			BudgetLimitUnit::Usd => {
				let usd = response.cost.as_ref()?.total();
				if usd <= Decimal::ZERO {
					return None;
				}
				// The wire unit is one millionth of a dollar. Do not lose positive
				// sub-micro charges or wrap an unexpectedly large cost.
				Some(
					usd
						.checked_mul(Decimal::from(1_000_000))
						.and_then(|n| n.ceil().to_u64())
						.unwrap_or(u64::MAX),
				)
			},
		}
	}
}

struct Batch {
	domain: SecretString,
	rules: Vec<Rule>,
}

pub(crate) struct Admission {
	target: Arc<Target>,
	batches: Vec<Batch>,
}

impl KubernetesBudgets {
	pub(crate) fn using_rls(&self) -> bool {
		self.rls.is_some()
	}
	pub(crate) fn rls_admission(
		&self,
		fields: &LoggingFields,
		req: &crate::http::Request,
		model: &str,
		provider: &str,
	) -> Option<Admission> {
		let binding = self.rls.as_ref()?;
		let matches = self
			.attributes
			.resolve(
				Some((self, fields)),
				req,
				Some((model, provider)),
				|e, s| Rule::new(binding, e, s),
			)
			.ok()?;
		let mut grouped: BTreeMap<&str, Vec<Rule>> = BTreeMap::new();
		for rule in matches {
			let domain = &binding.grants.get(&rule.name)?.domain;
			grouped
				.entry(domain.expose_secret())
				.or_default()
				.push(rule);
		}
		Some(Admission {
			target: binding.target.clone(),
			batches: grouped
				.into_iter()
				.map(|(domain, rules)| Batch {
					domain: SecretString::from(domain),
					rules,
				})
				.collect(),
		})
	}
}

const TIMEOUT: Duration = Duration::from_secs(1);
const PARALLEL: usize = 16;

impl Batch {
	// A long response can outlive the admission capability. Only renew
	// from current Gateway policies for the same owner and TLS endpoint.
	fn renew(&mut self, policies: &[Arc<KubernetesBudgets>], target: &Target) {
		let Some((uid, _)) = self.domain.expose_secret().split_once('.') else {
			return;
		};
		let mut renewed: Option<&SecretString> = None;
		self.rules.retain(|rule| {
			for binding in policies.iter().filter_map(|p| p.rls.as_ref()) {
				if binding.target.same_service(target)
					&& let Some(grant) = binding.grants.get(&rule.name)
					&& grant.counter == rule.counter
					&& grant
						.domain
						.expose_secret()
						.split_once('.')
						.is_some_and(|(next, _)| next == uid)
					&& renewed.is_none_or(|d| d.expose_secret() == grant.domain.expose_secret())
				{
					renewed.get_or_insert(&grant.domain);
					return true;
				}
			}
			false
		});
		if let Some(domain) = renewed {
			self.domain = domain.clone()
		}
	}

	async fn send(&self, channel: &GrpcChannel) -> Option<Vec<Code>> {
		let req = RateLimitRequest {
			domain: self.domain.expose_secret().to_owned(),
			descriptors: self.rules.iter().map(|r| r.descriptor.clone()).collect(),
			hits_addend: 0,
		};
		let mut client = RateLimitServiceClient::new(channel.clone());
		let resp = timeout(TIMEOUT, client.should_rate_limit(req))
			.await
			.ok()?
			.ok()?
			.into_inner();
		if resp.statuses.len() != self.rules.len() {
			return None;
		}
		Some(resp.statuses.iter().map(|s| s.code()).collect())
	}

	async fn blocked(&self, channel: &GrpcChannel) -> bool {
		let Some(status) = self.send(channel).await else {
			tracing::warn!(target: "budget", "RLS check failed, allowing request");
			return false;
		};
		let mut block = false;
		for (r, code) in self.rules.iter().zip(status) {
			if code == Code::OverLimit {
				tracing::warn!(target: "budget", budget = r.name, limit = ?r.limit, action = r.action.as_str(), "budget exceeded");
				block |= r.action == BudgetExceededAction::Block;
			}
		}
		block
	}
}

impl Admission {
	pub(crate) async fn check(
		self,
		inputs: &crate::ProxyInputs,
	) -> Result<Option<Settlement>, ProxyError> {
		if self.batches.is_empty() {
			return Ok(None);
		}
		let revision = inputs.stores.binds.read().policy_revision;
		let target = self.target;
		let channel = target
			.channel
			.get_or_try_init(|| {
				control::grpc_connector(
					inputs.upstream.clone(),
					target.address.clone(),
					AuthSource::None,
					RootCert::Static(target.ca.clone()),
					vec![],
				)
			})
			.await;
		let Ok(channel) = channel else {
			tracing::warn!(target: "budget", "RLS channel unavailable, allowing request");
			return Ok(None);
		};
		for group in self.batches.chunks(PARALLEL) {
			let mut requests = Vec::with_capacity(group.len());
			for batch in group {
				requests.push(batch.blocked(channel));
			}
			if futures::future::join_all(requests)
				.await
				.into_iter()
				.any(|blocked| blocked)
			{
				return Err(ProxyError::BudgetExceeded(BudgetExceeded {
					retry_after: None,
				}));
			}
		}

		Ok(Some(Settlement {
			revision,
			binds: inputs.stores.binds.clone(),
			target: target.clone(),
			channel: channel.clone(),
			batches: self.batches,
		}))
	}
}

pub(crate) struct Settlement {
	revision: u64,
	binds: crate::store::BindStoreUpdater,
	target: Arc<Target>,
	channel: GrpcChannel,
	batches: Vec<Batch>,
}

impl std::fmt::Debug for Settlement {
	fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
		f.debug_struct("RlsSettlement")
			.field("budgets", &self.batches.len())
			.finish_non_exhaustive()
	}
}
const MAX_PENDING: u32 = 1024;
static TASKS: Semaphore = Semaphore::const_new(MAX_PENDING as usize);

impl Settlement {
	pub(crate) async fn drain() {
		if timeout(Duration::from_secs(5), TASKS.acquire_many(MAX_PENDING))
			.await
			.is_err()
		{
			tracing::warn!(target: "budget","RLS settlement drain timed out");
		}
	}

	pub(crate) fn settle(mut self, response: &LLMContext) {
		// Only scan current policies if an update arrived during this request.
		{
			let active = self.binds.read();
			if active.policy_revision != self.revision {
				let policies = active.budget_policies();
				for batch in &mut self.batches {
					batch.renew(&policies, &self.target)
				}
			}
		}
		for batch in &mut self.batches {
			batch.rules.retain_mut(|rule| {
				let amount = rule.debit(response).unwrap_or_default();
				rule.descriptor.hits_addend = Some(amount);
				amount > 0
			});
		}
		self.batches.retain(|b| !b.rules.is_empty());
		if self.batches.is_empty() {
			return;
		}
		// Log completion is synchronous. Bound work and never retry a debit
		// after an ambiguous timeout on the non-idempotent RLS endpoint.

		let Ok(permit) = TASKS.try_acquire() else {
			tracing::warn!(target: "budget", "RLS settlement queue full");
			return;
		};
		let Ok(runtime) = tokio::runtime::Handle::try_current() else {
			return;
		};
		runtime.spawn(async move {
			let _permit = permit;
			stream::iter(self.batches)
				.for_each_concurrent(PARALLEL, |batch| {
					let channel = self.channel.clone();
					async move {
						if batch.send(&channel).await.is_none() {
							tracing::warn!(target: "budget", "RLS settlement failed")
						}
					}
				})
				.await;
		});
	}
}

#[cfg(test)]
mod tests {
	use super::*;
	use crate::types::proto::agent::{BudgetEnforcement, budget_enforcement};

	fn snapshot(domain: &str, service: &str) -> BudgetEnforcement {
		BudgetEnforcement {
			entries: vec![budget_enforcement::Entry {
				name: "team/limits/test".to_owned(),
				on_exceeded: "Block".to_owned(),
				limit_unit: "USD".to_owned(),
				amount: 5,
				alignment: "Fixed".to_owned(),
				window_unit: "Day".to_owned(),
				rls_domain: domain.to_owned(),
				..Default::default()
			}],
			rls: Some(budget_enforcement::RateLimitService {
				address: format!("https://{service}:8083"),
				ca_cert: vec![1, 2, 3].into(),
			}),
			..Default::default()
		}
	}

	#[test]
	fn rollout_selects_only_the_startup_backend() {
		let mut both = snapshot("uid.first", "primary");
		both.rollout = true;
		both.block_unmatched = true;
		both.entries[0].block_unresolved = true;
		let mut calendar = both.entries[0].clone();
		calendar.name = "team/limits/monthly".into();
		calendar.alignment = "Calendar".into();
		calendar.window_unit = "Month".into();
		calendar.rls_domain.clear();
		both.entries.push(calendar);
		let mut pg = both.clone();
		KubernetesBudgets::select_backend(&mut pg, true).unwrap();
		let current = KubernetesBudgets::compile(&pg).unwrap();
		assert!(!current.using_rls() && current.block_unmatched);
		assert_eq!(current.attributes.entries.len(), 2);
		assert!(pg.entries[0].block_unresolved);

		KubernetesBudgets::select_backend(&mut both, false).unwrap();
		let previous = KubernetesBudgets::compile(&both).unwrap();
		assert!(previous.using_rls() && !previous.block_unmatched);
		assert_eq!(previous.attributes.entries.len(), 1);
		assert!(!both.entries[0].block_unresolved);
		assert!(KubernetesBudgets::select_backend(&mut pg, false).is_err());
		assert!(KubernetesBudgets::select_backend(&mut both, true).is_err());
	}
	#[test]
	fn missing_class_identity_during_rollout_disables_only_rls() {
		let mut both = snapshot("", "primary");
		both.rollout = true;
		both.rls = None;
		both.block_unmatched = true;
		assert!(KubernetesBudgets::select_backend(&mut both.clone(), false).is_err());
		both.rls_unavailable = true;
		let mut pg = both.clone();
		KubernetesBudgets::select_backend(&mut pg, true).unwrap();
		let current = KubernetesBudgets::compile(&pg).unwrap();
		assert!(current.block_unmatched && !current.disabled);
		assert_eq!(current.attributes.entries.len(), 1);
		let mut legacy = both.clone();
		KubernetesBudgets::select_backend(&mut legacy, false).unwrap();
		let previous = KubernetesBudgets::compile(&legacy).unwrap();
		assert!(previous.disabled && previous.attributes.entries.is_empty());
		both.rollout = false;
		assert!(KubernetesBudgets::select_backend(&mut both, false).is_err());
		both.rollout = true;
		both.entries[0].rls_domain = "unsigned".into();
		assert!(KubernetesBudgets::select_backend(&mut both, true).is_err());
	}
	#[test]
	fn only_rls_groups_missing_wildcard_values() {
		let mut spec = snapshot("uid.first", "primary");
		let item = &mut spec.entries[0];
		item.subject.insert("user".into(), "*".into());
		item.subject.insert("model".into(), "mini".into());
		let mut exact = item.clone();
		exact.name = "team/limits/exact".into();
		exact.subject.insert("user".into(), "alice".into());
		spec.entries.push(exact);
		let policy = KubernetesBudgets::compile(&spec).unwrap();
		let raw = crate::serdes::yaml::from_str(r#"user: 'request.headers["x-user"]'"#).unwrap();
		let fields = crate::config::standard_attributes(Some(&raw)).unwrap();
		let matches = |user: Option<&str>, model: &str| {
			let mut req = crate::http::Request::default();
			if let Some(user) = user {
				req.headers_mut().insert("x-user", user.parse().unwrap());
			}
			policy
				.rls_admission(&fields, &req, model, "openai")
				.unwrap()
				.batches
				.into_iter()
				.flat_map(|b| b.rules)
				.map(|r| r.descriptor.entries)
				.collect::<Vec<_>>()
		};
		let missing = matches(None, "mini");
		assert_eq!(missing.len(), 1);
		assert_eq!(missing[0][0].value, "test");
		assert_eq!(missing, matches(Some(""), "mini"));
		assert_ne!(missing, matches(Some("missing"), "mini"));
		assert!(matches(None, "other").is_empty());
		let alice = matches(Some("alice"), "mini");
		assert_eq!(alice.len(), 1);
		assert_eq!(alice[0][0].value, "exact");
		spec.rls = None;
		for item in &mut spec.entries {
			item.rls_domain.clear()
		}
		let pg = KubernetesBudgets::compile(&spec).unwrap();
		assert!(
			pg.attributes
				.matches(
					Some((&pg, &fields)),
					&crate::http::Request::default(),
					"mini",
					"openai"
				)
				.unwrap()
				.is_empty()
		);
	}
	#[test]
	fn rls_credential_rotation_preserves_the_admitted_owner() {
		let policy = |domain: &str, service: &str| {
			Arc::new(KubernetesBudgets::compile(&snapshot(domain, service)).unwrap())
		};
		let old = policy("uid.first", "primary");
		let binding = old.rls.as_ref().unwrap();
		let target = &binding.target;
		let admitted = || Rule::new(binding, &old.attributes.entries[0], &BTreeMap::new());
		let mut batch = Batch {
			domain: SecretString::from("uid.first"),
			rules: vec![admitted()],
		};
		batch.renew(
			&[
				policy("replacement.second", "primary"),
				policy("uid.third", "other"),
			],
			target,
		);
		assert!(batch.rules.is_empty());
		batch.rules.push(admitted());
		batch.renew(&[policy("uid.fourth", "primary")], target);
		assert_eq!(batch.domain.expose_secret(), "uid.fourth");
		assert!(!format!("{old:?}").contains("uid.first"));
		assert!(!serde_json::to_string(&old).unwrap().contains("uid.first"));
		let mut bad = snapshot("uid.first", "primary");
		bad.rls.as_mut().unwrap().address = "http://plain:8083".into();
		assert!(KubernetesBudgets::compile(&bad).is_err());
	}

	#[tokio::test]
	async fn graceful_shutdown_waits_for_pending_debits() {
		let permit = TASKS.acquire().await.unwrap();
		let mut drain = Box::pin(Settlement::drain());
		assert!(futures::poll!(&mut drain).is_pending());
		drop(permit);
		timeout(Duration::from_secs(1), drain).await.unwrap();
	}

	#[test]
	fn replacing_one_entry_preserves_the_other_debit() {
		let mut spec = snapshot("uid.first", "primary");
		let mut second = spec.entries[0].clone();
		second.name = "team/limits/second".to_string();
		second.window_unit = "Month".into();
		spec.entries.push(second);
		let old = KubernetesBudgets::compile(&spec).unwrap();
		for (case, keep) in [
			("delete", 0),
			("delete", 1),
			("unit", 0),
			("window", 1),
			("subject", 0),
		] {
			let mut current = spec.clone();
			let retained = &mut current.entries[keep];
			retained.rls_domain = "uid.new".to_owned();
			retained.amount += 1;
			retained.on_exceeded = "Audit".into();
			let changed = &mut current.entries[1 - keep];
			match case {
				"delete" => {
					current.entries.remove(1 - keep);
				},
				"unit" => changed.limit_unit = "Tokens".into(),
				"window" => changed.window_unit = "Week".into(),
				_ => {
					changed.subject.insert("user".into(), "bob".into());
				},
			}
			let active = Arc::new(KubernetesBudgets::compile(&current).unwrap());
			let mut batch = Batch {
				domain: SecretString::from("uid.first"),
				rules: old
					.attributes
					.entries
					.iter()
					.map(|e| Rule::new(old.rls.as_ref().unwrap(), e, &BTreeMap::new()))
					.collect(),
			};
			batch.renew(&[active], &old.rls.as_ref().unwrap().target);
			assert_eq!(batch.domain.expose_secret(), "uid.new");
			assert_eq!(batch.rules.len(), 1);
			assert_eq!(batch.rules[0].name, spec.entries[keep].name);
		}
	}
	#[test]
	fn rls_debit_uses_reported_tokens_or_priced_microdollars() {
		let policy = KubernetesBudgets::compile(&snapshot("uid.first", "primary")).unwrap();
		let mut rule = Rule::new(
			policy.rls.as_ref().unwrap(),
			&policy.attributes.entries[0],
			&BTreeMap::new(),
		);
		let mut usage = LLMContext::from(crate::llm::LLMRequest::default());
		assert_eq!(rule.debit(&usage), None);
		usage.cost = Some(Default::default());
		assert_eq!(rule.debit(&usage), None);
		usage.cost.as_mut().unwrap().input = Decimal::new(4, 2);
		assert_eq!(rule.debit(&usage), Some(40_000));
		usage.cost.as_mut().unwrap().input = Decimal::new(1, 7);
		assert_eq!(rule.debit(&usage), Some(1));
		rule.limit.unit = BudgetLimitUnit::Tokens;
		assert_eq!(rule.debit(&usage), None);
		usage.total_tokens = Some(110);
		assert_eq!(rule.debit(&usage), Some(110));
	}
}
