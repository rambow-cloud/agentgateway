//! Kubernetes windows are an xDS contract. Standalone keeps its duration-only schema.
use std::sync::LazyLock;

use anyhow::{Context, ensure};
use jiff::civil::Date;
use jiff::tz::{TimeZone, TimeZoneDatabase};
use jiff::{Timestamp, ToSpan};

use super::*;

#[derive(Clone, Debug, PartialEq)]
pub struct KubernetesWindow(Period);

#[derive(Clone, Debug, PartialEq)]
enum Period {
	Fixed(Duration),
	Calendar {
		yearly: bool,
		name: String,
		zone: TimeZone,
	},
}

impl KubernetesWindow {
	pub fn new(unit: &str, alignment: &str, time_zone: Option<&str>) -> anyhow::Result<Self> {
		let days = match unit {
			"Day" => 1,
			"Week" => 7,
			"Month" => 30,
			"Year" => 365,
			_ => anyhow::bail!("invalid budget window unit"),
		};
		if alignment == "Fixed" {
			ensure!(time_zone.is_none(), "timeZone requires Calendar");
			return Ok(Self(Period::Fixed(Duration::from_secs(days * 86400))));
		}
		ensure!(
			alignment == "Calendar" && matches!(unit, "Month" | "Year"),
			"Calendar requires Month or Year"
		);
		let name = time_zone.unwrap_or("UTC");
		static VALID: LazyLock<regex::Regex> = LazyLock::new(|| {
			regex::Regex::new(r"^(UTC|[A-Za-z_]+/[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+)?)$")
				.expect("CRD timeZone pattern")
		});
		ensure!(
			name.len() <= 64 && VALID.is_match(name),
			"invalid budget timeZone"
		);
		// Use the bundled database even on minimal images. Jiff lookup is case-insensitive,
		// whereas a misspelled IANA name must fall back to UTC without losing its identity.
		static ZONES: LazyLock<TimeZoneDatabase> = LazyLock::new(TimeZoneDatabase::bundled);
		let zone = ZONES
			.get(name)
			.ok()
			.filter(|z| z.iana_name() == Some(name))
			.unwrap_or(TimeZone::UTC);
		Ok(Self(Period::Calendar {
			yearly: unit == "Year",
			name: name.to_owned(),
			zone,
		}))
	}

	pub(super) fn bounds(&self, now: UnixDate) -> anyhow::Result<(UnixDate, UnixDate)> {
		match &self.0 {
			Period::Fixed(length) => budget_window(now, *length),
			Period::Calendar { yearly, zone, .. } => {
				let local =
					Timestamp::from_millisecond(now.timestamp_millis())?.to_zoned_datetime(zone.clone());
				let start = Date::new(local.year(), if *yearly { 1 } else { local.month() }, 1)?;
				let end = start.checked_add(if *yearly { 1.year() } else { 1.month() })?;
				let midnight = |date: Date| -> anyhow::Result<UnixDate> {
					let ts = date.to_zoned_datetime(zone.clone())?.timestamp();
					UnixDate::from_timestamp_millis(ts.as_millisecond()).context("invalid budget boundary")
				};
				Ok((midnight(start)?, midnight(end)?))
			},
		}
	}

	// A change of unit, alignment or requested zone starts a new allowance even
	// when two zones currently have identical UTC offsets.
	pub(super) fn id(&self, scope: &str, unit: BudgetLimitUnit) -> String {
		let (kind, name) = match &self.0 {
			Period::Fixed(duration) => (duration.as_secs(), ""),
			Period::Calendar { yearly, name, .. } => (u64::from(*yearly), name.as_str()),
		};
		let key = serde_json::to_string(&(scope, unit.as_str(), kind, name)).expect("budget identity");
		format!(
			"kubernetes:{}",
			hex::encode(crate::crypto::digest::sha256(key.as_bytes()))
		)
	}
}

#[cfg(test)]
mod tests {
	use super::*;

	fn at(s: &str) -> UnixDate {
		s.parse().unwrap()
	}

	#[test]
	fn fixed_periods_and_invalid_combinations() {
		let now = at("2026-12-22T11:39:00Z");
		for (unit, days) in [("Day", 1), ("Week", 7), ("Month", 30), ("Year", 365)] {
			let (start, end) = KubernetesWindow::new(unit, "Fixed", None)
				.unwrap()
				.bounds(now)
				.unwrap();
			assert_eq!((end - start).num_days(), days);
			assert_eq!(start.timestamp() % (days * 86400), 0);
			assert!(start <= now && now < end);
		}
		for (unit, alignment, zone) in [
			("Day", "Calendar", None),
			("Week", "Calendar", None),
			("Month", "Fixed", Some("UTC")),
			("Year", "Calendar", Some("PST")),
			("Year", "Calendar", Some("area/../../other")),
			("Hour", "Fixed", None),
			("Year", "Rolling", None),
		] {
			assert!(KubernetesWindow::new(unit, alignment, zone).is_err());
		}
	}

	#[test]
	fn calendar_boundaries_and_counter_identity() {
		let month = |zone| KubernetesWindow::new("Month", "Calendar", zone).unwrap();
		let la = month(Some("America/Los_Angeles"));
		for (now, start, end) in [
			(
				"2026-12-09T13:00:00Z",
				"2026-12-01T08:00:00Z",
				"2027-01-01T08:00:00Z",
			),
			(
				"2026-07-01T07:00:00Z",
				"2026-07-01T07:00:00Z",
				"2026-08-01T07:00:00Z",
			),
			(
				"2024-03-01T07:59:59Z",
				"2024-02-01T08:00:00Z",
				"2024-03-01T08:00:00Z",
			),
			(
				"2024-03-01T08:00:00Z",
				"2024-03-01T08:00:00Z",
				"2024-04-01T07:00:00Z",
			),
		] {
			assert_eq!(la.bounds(at(now)).unwrap(), (at(start), at(end)));
		}
		let now = at("2024-07-08T09:00:00Z");
		let year = KubernetesWindow::new("Year", "Calendar", Some("Europe/Berlin")).unwrap();
		assert_eq!(
			year.bounds(now).unwrap(),
			(at("2023-12-31T23:00:00Z"), at("2024-12-31T23:00:00Z"))
		);
		let utc = month(None);
		for zone in ["America/Nowhere", "america/los_angeles"] {
			let fallback = month(Some(zone));
			assert_eq!(fallback.bounds(now).unwrap(), utc.bounds(now).unwrap());
			assert_ne!(
				fallback.id("scope", BudgetLimitUnit::Usd),
				utc.id("scope", BudgetLimitUnit::Usd)
			);
		}
		assert_eq!(utc, month(Some("UTC")));
		assert_ne!(
			utc.id("scope", BudgetLimitUnit::Tokens),
			utc.id("scope", BudgetLimitUnit::Usd)
		);
		assert_ne!(
			utc.id("scope", BudgetLimitUnit::Tokens),
			KubernetesWindow::new("Month", "Fixed", None)
				.unwrap()
				.id("scope", BudgetLimitUnit::Tokens)
		);
	}
}
