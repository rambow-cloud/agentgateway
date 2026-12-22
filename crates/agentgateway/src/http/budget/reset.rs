use std::collections::BTreeMap;

use super::*;
use crate::database::DatabasePool;

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub(crate) struct ResetScope {
	pub name: String,
	pub subject: BTreeMap<String, String>,
	pub window_start: i64,
}

impl BudgetPolicy {
	pub(crate) fn active_attributes(&self) -> Arc<AttributeBudgets> {
		self.attributes.read().unwrap().clone()
	}

	/// The UI authorizes the target against a freshly loaded resource and its active scopes.
	/// Serialize with flushes but let requests continue to settle during the database write.
	pub(crate) async fn reset_scope(
		&self,
		target: &ResetScope,
		active: &Arc<AttributeBudgets>,
	) -> anyhow::Result<bool> {
		let pool = self.database.get().context("budget database unavailable")?;
		let id = attribute_id(&serde_json::to_string(&(&target.name, &target.subject))?);
		let _guard = self.flush_lock.lock().await;
		if self.xds_postgres || !Arc::ptr_eq(active, &self.attributes.read().unwrap()) {
			return Ok(false);
		}
		let now = Utc::now();
		let (unit, end, pending) = {
			let Some(counter) = self.counters.get(&id) else {
				return Ok(false);
			};
			if (counter.definition.is_none() && counter.stored_scope.is_none())
				|| counter.window_start.timestamp_millis() != target.window_start
				|| now >= counter.window_end
			{
				return Ok(false);
			}
			(
				counter.unit.context("missing budget unit")?,
				counter.window_end,
				counter.pending,
			)
		};
		const RESET: &str = "UPDATE budget_usage SET used_amount=0, updated_at=$1
			WHERE budget_id=$2 AND unit=$3 AND window_start=$4 AND window_end=$5";
		macro_rules! clear {
			($db:expr) => {
				sqlx::query(RESET)
					.bind(now.timestamp_millis())
					.bind(&id)
					.bind(unit.as_str())
					.bind(target.window_start)
					.bind(end.timestamp_millis())
					.execute($db)
					.await?
			};
		}
		match pool {
			DatabasePool::Sqlite(db) => {
				clear!(db);
			},
			DatabasePool::Postgres(db) => {
				clear!(db);
			},
		}
		if let Some(mut counter) = self.counters.get_mut(&id)
			&& counter.window_start.timestamp_millis() == target.window_start
			&& counter.window_end == end
			&& counter.unit == Some(unit)
		{
			counter.pending -= pending;
			counter.amount = counter.pending;
			counter.updated_at = Utc::now();
		}
		Ok(true)
	}
}
