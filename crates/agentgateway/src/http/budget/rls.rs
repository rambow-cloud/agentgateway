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
	domains: BTreeMap<String, SecretString>,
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
				&& snapshot
					.entries
					.iter()
					.all(|e| !e.rls_domain.is_empty() && !e.block_unresolved && e.alignment == "Fixed"),
			"unsupported RLS policy"
		);
		Ok(Some(Self {
			target: Arc::new(Target {
				address: service.address.clone(),
				ca: crate::Bytes::copy_from_slice(&service.ca_cert),
				channel: OnceCell::new(),
			}),
			domains: snapshot
				.entries
				.iter()
				.map(|e| (e.name.clone(), SecretString::from(e.rls_domain.clone())))
				.collect(),
		}))
	}
	pub(super) fn include(&mut self, other: &Self) -> bool {
		if !self.target.same_service(&other.target) {
			return false;
		}
		self.domains.extend(other.domains.clone());
		true
	}
}

struct Rule {
	name: String,
	limit: BudgetLimit,
	action: BudgetExceededAction,
	descriptor: RateLimitDescriptor,
}

impl Rule {
	fn new(entry: &AttributeBudget, scope: &BTreeMap<&String, &str>) -> Self {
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
			.resolve(Some((self, fields)), req, model, provider, Rule::new)
			.ok()?;
		let mut grouped: BTreeMap<&str, Vec<Rule>> = BTreeMap::new();
		for rule in matches {
			let domain = binding.domains.get(&rule.name)?;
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
		let name = &self.rules[0].name;
		for binding in policies.iter().filter_map(|p| p.rls.as_ref()) {
			if binding.target.same_service(target)
				&& let Some(domain) = binding.domains.get(name)
				&& domain
					.expose_secret()
					.split_once('.')
					.is_some_and(|(next, _)| next == uid)
			{
				self.domain = domain.clone();
				return;
			}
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
			refresh: (
				std::time::Instant::now(),
				inputs.stores.binds.clone(),
				target.clone(),
			),
			channel: channel.clone(),
			batches: self.batches,
		}))
	}
}

pub(crate) struct Settlement {
	refresh: (
		std::time::Instant,
		crate::store::BindStoreUpdater,
		Arc<Target>,
	),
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
impl Settlement {
	pub(crate) fn settle(mut self, response: &LLMContext) {
		let (start, binds, target) = self.refresh;
		if start.elapsed() >= Duration::from_secs(60) {
			let policies = binds.read().budget_policies();
			for batch in &mut self.batches {
				batch.renew(&policies, &target)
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
		static TASKS: Semaphore = Semaphore::const_new(1024);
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
	fn rls_credential_rotation_preserves_the_admitted_owner() {
		let policy = |domain: &str, service: &str| {
			Arc::new(KubernetesBudgets::compile(&snapshot(domain, service)).unwrap())
		};
		let old = policy("uid.first", "primary");
		let target = &old.rls.as_ref().unwrap().target;
		let mut batch = Batch {
			domain: SecretString::from("uid.first"),
			rules: vec![Rule::new(&old.attributes.entries[0], &BTreeMap::new())],
		};
		batch.renew(
			&[
				policy("replacement.second", "primary"),
				policy("uid.third", "other"),
			],
			target,
		);
		assert_eq!(batch.domain.expose_secret(), "uid.first");
		batch.renew(&[policy("uid.fourth", "primary")], target);
		assert_eq!(batch.domain.expose_secret(), "uid.fourth");
		assert!(!format!("{old:?}").contains("uid.first"));
		assert!(!serde_json::to_string(&old).unwrap().contains("uid.first"));
		let mut bad = snapshot("uid.first", "primary");
		bad.rls.as_mut().unwrap().address = "http://plain:8083".into();
		assert!(KubernetesBudgets::compile(&bad).is_err());
	}

	#[test]
	fn rls_debit_uses_reported_tokens_or_priced_microdollars() {
		let policy = KubernetesBudgets::compile(&snapshot("uid.first", "primary")).unwrap();
		let mut rule = Rule::new(&policy.attributes.entries[0], &BTreeMap::new());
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
