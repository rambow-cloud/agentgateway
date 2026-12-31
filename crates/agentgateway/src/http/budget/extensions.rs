use dashmap::DashMap;
use rust_decimal::Decimal;

use super::{BudgetLimitUnit, UnixDate};

/// A time-bounded temporary allowance increment bound to one specific budget counter
/// (which already uniquely identifies the target budget entry and resolved subject).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TemporaryExtension {
	pub id: String,
	pub approval_id: String,
	pub budget_id: String,
	pub unit: BudgetLimitUnit,
	pub delta: Decimal,
	pub effective_from: UnixDate,
	pub expires_at: UnixDate,
	pub revoked_at: Option<UnixDate>,
}

impl TemporaryExtension {
	pub fn is_active(&self, unit: BudgetLimitUnit, now: UnixDate) -> bool {
		self.unit == unit
			&& self.delta > Decimal::ZERO
			&& self.revoked_at.is_none()
			&& self.effective_from <= now
			&& now < self.expires_at
	}
}

#[derive(Debug, Default)]
pub struct ExtensionRegistry {
	by_budget: DashMap<String, Vec<TemporaryExtension>>,
}

impl ExtensionRegistry {
	/// Grants a temporary extension idempotently by `approval_id`.
	/// Returns `Ok(true)` if inserted, `Ok(false)` if this `approval_id` was already applied.
	pub fn grant(&self, ext: TemporaryExtension) -> anyhow::Result<bool> {
		anyhow::ensure!(!ext.id.is_empty(), "extension id is required");
		anyhow::ensure!(!ext.approval_id.is_empty(), "approval id is required");
		anyhow::ensure!(!ext.budget_id.is_empty(), "budget id is required");
		anyhow::ensure!(
			ext.delta > Decimal::ZERO,
			"temporary extension delta must be positive"
		);
		anyhow::ensure!(
			ext.effective_from < ext.expires_at,
			"temporary extension effective_from must precede expires_at"
		);
		let mut entry = self.by_budget.entry(ext.budget_id.clone()).or_default();
		if entry
			.iter()
			.any(|existing| existing.approval_id == ext.approval_id || existing.id == ext.id)
		{
			return Ok(false);
		}
		entry.push(ext);
		Ok(true)
	}

	/// Revokes an extension immediately (idempotent).
	pub fn revoke(&self, id: &str, now: UnixDate) -> bool {
		for mut list in self.by_budget.iter_mut() {
			if let Some(ext) = list.iter_mut().find(|e| e.id == id) {
				if ext.revoked_at.is_none() {
					ext.revoked_at = Some(now);
				}
				return true;
			}
		}
		false
	}

	/// Returns the total active delta for one specific `(budget_id, unit)` at `now`.
	/// Never amplifies limits for other subjects, units, or expired/future/revoked grants.
	pub fn effective_delta(&self, budget_id: &str, unit: BudgetLimitUnit, now: UnixDate) -> Decimal {
		let Some(list) = self.by_budget.get(budget_id) else {
			return Decimal::ZERO;
		};
		list
			.iter()
			.filter(|e| e.is_active(unit, now))
			.fold(Decimal::ZERO, |acc, e| acc + e.delta)
	}

	/// Reclaims expired and revoked extensions.
	pub fn gc(&self, now: UnixDate) -> usize {
		let mut removed = 0usize;
		self.by_budget.retain(|_, list| {
			let before = list.len();
			list.retain(|e| e.revoked_at.is_none() && now < e.expires_at);
			removed += before - list.len();
			!list.is_empty()
		});
		removed
	}
}

#[cfg(test)]
mod tests {
	use chrono::{TimeDelta, Utc};

	use super::*;

	#[test]
	fn extension_applies_only_to_subject_unit_and_window() {
		let reg = ExtensionRegistry::default();
		let now = Utc::now();
		let ext = TemporaryExtension {
			id: "ext-1".into(),
			approval_id: "appr-1".into(),
			budget_id: "alice-monthly".into(),
			unit: BudgetLimitUnit::Usd,
			delta: Decimal::from(20),
			effective_from: now - TimeDelta::minutes(1),
			expires_at: now + TimeDelta::hours(1),
			revoked_at: None,
		};
		assert!(reg.grant(ext.clone()).unwrap());
		// Idempotent replay of same approval
		assert!(!reg.grant(ext).unwrap());

		// Base 100 + 20 = 120 for alice, still 100 for bob, still 0 for Tokens unit
		assert_eq!(
			reg.effective_delta("alice-monthly", BudgetLimitUnit::Usd, now),
			Decimal::from(20)
		);
		assert_eq!(
			reg.effective_delta("bob-monthly", BudgetLimitUnit::Usd, now),
			Decimal::ZERO
		);
		assert_eq!(
			reg.effective_delta("alice-monthly", BudgetLimitUnit::Tokens, now),
			Decimal::ZERO
		);

		// Not active before effective_from or at/after expires_at
		assert_eq!(
			reg.effective_delta(
				"alice-monthly",
				BudgetLimitUnit::Usd,
				now - TimeDelta::minutes(2)
			),
			Decimal::ZERO
		);
		assert_eq!(
			reg.effective_delta(
				"alice-monthly",
				BudgetLimitUnit::Usd,
				now + TimeDelta::hours(1)
			),
			Decimal::ZERO
		);

		// Revocation immediately stops delta (and is idempotent)
		assert!(reg.revoke("ext-1", now));
		assert!(reg.revoke("ext-1", now));
		assert_eq!(
			reg.effective_delta("alice-monthly", BudgetLimitUnit::Usd, now),
			Decimal::ZERO
		);
		assert_eq!(reg.gc(now), 1);
	}
}
