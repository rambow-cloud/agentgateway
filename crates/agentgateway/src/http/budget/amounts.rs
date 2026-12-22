//! YAML's generic number deserializer passes fractional scalars through f64.
//! After the normal schema/type checks, read just the budget scalars as text
//! so even the last nanodollar is preserved.
use super::*;
use crate::http::apikey::LocalAPIKey;

#[derive(Deserialize)]
struct File {
	llm: Option<Llm>,
	#[serde(default, rename = "apiKeys")]
	keys: Vec<Key>,
}
#[derive(Deserialize, Default)]
struct Llm {
	#[serde(default)]
	budgets: Vec<Entry>,
	policies: Option<Policies>,
}
#[derive(Deserialize)]
struct Policies {
	#[serde(rename = "apiKey")]
	api_key: Option<Keys>,
}
#[derive(Deserialize)]
struct Keys {
	#[serde(default)]
	keys: Vec<Key>,
}
#[derive(Deserialize)]
struct Key {
	#[serde(default)]
	budgets: Vec<Entry>,
}
#[derive(Deserialize)]
struct Entry {
	#[serde(default)]
	name: String,
	limit: Limit,
}
#[derive(Deserialize)]
struct Limit {
	amount: String,
}

impl Entry {
	fn amount(&self) -> anyhow::Result<BudgetAmount> {
		let text = &self.limit.amount;
		let value = if let Some((base, _)) = text.split_once(['e', 'E']) {
			Decimal::from_str_exact(base).map_err(|e| anyhow::anyhow!("invalid budget amount: {e}"))?;
			Decimal::from_scientific(text).map_err(|e| anyhow::anyhow!("invalid budget amount: {e}"))?
		} else {
			Decimal::from_str_exact(text).map_err(|e| anyhow::anyhow!("invalid budget amount: {e}"))?
		};
		anyhow::ensure!(value >= Decimal::ZERO, "budget amount must not be negative");
		Ok(BudgetAmount(value))
	}
}

pub(crate) fn restore(
	source: &str,
	entries: &mut [AttributeBudget],
	global: &mut [LocalAPIKey],
	local: &mut [LocalAPIKey],
) -> anyhow::Result<()> {
	let has_budgets = |k: &LocalAPIKey| match k {
		LocalAPIKey::Key { budgets, .. } | LocalAPIKey::Sha256 { budgets, .. } => !budgets.is_empty(),
	};
	if entries.is_empty() && !global.iter().chain(local.iter()).any(has_budgets) {
		return Ok(());
	}
	let source: File = crate::yaml::from_str(source)?;
	let llm = source.llm.unwrap_or_default();
	for (entry, raw) in entries.iter_mut().zip(&llm.budgets) {
		entry.limit.amount = raw.amount()?;
	}
	let keys = llm
		.policies
		.and_then(|p| p.api_key)
		.map(|k| k.keys)
		.unwrap_or_default();
	for (key, raw) in global
		.iter_mut()
		.zip(source.keys)
		.chain(local.iter_mut().zip(keys))
	{
		let (LocalAPIKey::Key { budgets, .. } | LocalAPIKey::Sha256 { budgets, .. }) = key;
		for (entry, raw) in budgets.iter_mut().zip(raw.budgets) {
			entry.limit.amount = raw.amount()?;
		}
	}
	Ok(())
}

// Hybrid storage overlays managed resources on a generic JSON document.
// Keep original YAML scalar spellings if the JSON conversion lost precision.
pub(crate) fn render_overlay(base: &str, merged: &serde_json::Value) -> anyhow::Result<String> {
	fn exact(source: &str) -> anyhow::Result<HashMap<(usize, usize, usize), Decimal>> {
		let file: File = crate::yaml::from_str(source)?;
		let llm = file.llm.unwrap_or_default();
		let keys = llm
			.policies
			.and_then(|p| p.api_key)
			.map(|k| k.keys)
			.unwrap_or_default();
		let mut values = HashMap::new();
		for (kind, group) in [
			vec![Key {
				budgets: llm.budgets,
			}],
			file.keys,
			keys,
		]
		.into_iter()
		.enumerate()
		{
			for (i, key) in group.iter().enumerate() {
				for (j, budget) in key.budgets.iter().enumerate() {
					values.insert((kind, i, j), budget.amount()?.decimal());
				}
			}
		}
		Ok(values)
	}
	let rendered = crate::yaml::to_string(merged)?;
	if ["/llm/budgets", "/apiKeys", "/llm/policies/apiKey/keys"]
		.iter()
		.all(|path| merged.pointer(path).is_none())
	{
		return Ok(rendered);
	}
	let original = exact(base)?;
	let preserves = |source: &str| -> anyhow::Result<bool> {
		let values = exact(source)?;
		Ok(
			original
				.iter()
				.all(|(key, value)| values.get(key) == Some(value)),
		)
	};
	if original.is_empty() || preserves(&rendered)? {
		return Ok(rendered);
	}
	let mut yaml = yaml_serde_edit::YamlObject::<serde_json::Value>::parse(base)?;
	yaml.set(merged.clone())?;
	anyhow::ensure!(
		preserves(yaml.get_string())?,
		"failed to preserve exact budget amounts"
	);
	Ok(yaml.get_string().to_owned())
}

// Validate the wire amount before the resource API persists a generic JSON
// number. Never silently round a fractional token or a high precision USD cap.
pub(crate) fn validate_request(source: &str, batch: bool) -> anyhow::Result<()> {
	#[derive(Deserialize)]
	struct Item {
		value: Entry,
	}
	#[derive(Deserialize)]
	struct Batch {
		resources: Vec<Item>,
	}
	let items = if batch {
		crate::yaml::from_str::<Batch>(source)?.resources
	} else {
		vec![crate::yaml::from_str::<Item>(source)?]
	};
	for (i, item) in items.iter().enumerate() {
		anyhow::ensure!(
			serde_json::from_str::<BudgetAmount>(&item.value.limit.amount)?.decimal()
				== item.value.amount()?.decimal(),
			"resources[{i}].value.limit.amount would lose precision. Use the YAML configuration file."
		);
	}
	Ok(())
}

/// Limits whose exact literal cannot pass through a generic JSON value.
pub(crate) fn precise_limits(source: &str) -> anyhow::Result<HashMap<String, String>> {
	let file: File = crate::yaml::from_str(source)?;
	let mut limits = HashMap::new();
	let parsed: serde_json::Value = crate::yaml::from_str(source)?;
	for (i, entry) in file.llm.unwrap_or_default().budgets.into_iter().enumerate() {
		let encoded = &parsed["llm"]["budgets"][i]["limit"]["amount"];
		if !encoded.is_number() {
			// Leave environment references untouched until runtime expansion.
			continue;
		}
		let amount = entry.amount()?;
		if serde_json::from_value::<BudgetAmount>(encoded.clone())?.decimal() != amount.decimal() {
			limits.insert(entry.name, amount.to_string());
		}
	}
	Ok(limits)
}

#[test]
fn precise_file_limits_respect_yaml_types() {
	let values = precise_limits(
		r#"
llm:
  budgets:
  - {name: normal, limit: {amount: 9007199254740993}}
  - {name: decimal, limit: {amount: 9007199254740993.0}}
  - {name: exponent, limit: {amount: 9007199254740993e0}}
  - {name: variable, limit: {amount: $BUDGET_LIMIT}}
"#,
	)
	.unwrap();
	assert_eq!(values.len(), 2);
	for key in ["decimal", "exponent"] {
		assert_eq!(
			values[key].parse::<Decimal>().unwrap(),
			Decimal::from(9007199254740993i64)
		);
	}
}
