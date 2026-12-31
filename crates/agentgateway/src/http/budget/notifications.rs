use std::collections::HashSet;
use std::net::IpAddr;
use std::sync::Arc;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::Duration;

use chrono::Utc;
use dashmap::DashMap;
use rust_decimal::Decimal;
use serde_json::json;

use super::{BudgetLimitUnit, UnixDate};
use crate::{apply, schema_de};

#[apply(schema_de!)]
#[derive(Copy, PartialEq, Eq)]
pub enum NotificationChannelType {
	Webhook,
	Slack,
}

#[apply(schema_de!)]
#[derive(PartialEq, Eq)]
pub struct NotificationHeader {
	pub name: String,
	pub value: String,
}

#[apply(schema_de!)]
#[derive(PartialEq, Eq)]
pub struct NotificationSecretRef {
	#[serde(default)]
	pub group: Option<String>,
	#[serde(default)]
	pub kind: Option<String>,
	pub name: String,
	pub key: String,
}

#[apply(schema_de!)]
#[derive(PartialEq, Eq)]
pub struct NotificationChannel {
	#[serde(rename = "type")]
	pub channel_type: NotificationChannelType,
	pub url: String,
	#[serde(default)]
	pub name: Option<String>,
	#[serde(default)]
	pub headers: Vec<NotificationHeader>,
	#[serde(default)]
	pub body: Option<String>,
	#[serde(default)]
	pub secret_ref: Option<NotificationSecretRef>,
}

#[apply(schema_de!)]
#[derive(PartialEq, Eq)]
pub struct BudgetNotification {
	pub threshold_percent: u8,
	#[serde(default)]
	pub channels: Vec<NotificationChannel>,
}

#[derive(Debug, Clone)]
pub struct ThresholdEvent {
	pub budget_id: String,
	pub budget_name: String,
	pub subject: String,
	pub threshold_percent: u8,
	pub used: Decimal,
	pub limit: Decimal,
	pub remaining: Decimal,
	pub unit: BudgetLimitUnit,
	pub window_start: UnixDate,
	pub window_end: UnixDate,
	pub triggered_at: UnixDate,
	pub channels: Vec<NotificationChannel>,
}

#[derive(Debug, Default)]
pub struct DeliveryStats {
	pub delivered: AtomicU64,
	pub failed: AtomicU64,
	pub blocked_destination: AtomicU64,
}

#[derive(Debug, Default)]
pub struct NotificationTracker {
	/// Keyed by `(budget_id, window_start_ms, threshold_percent)` so alerts fire at most once
	/// per resolved subject, budget window, and threshold.
	fired: DashMap<(String, i64, u8), UnixDate>,
	pub stats: Arc<DeliveryStats>,
}

impl NotificationTracker {
	pub fn validate_notifications(notifications: &[BudgetNotification]) -> anyhow::Result<()> {
		anyhow::ensure!(
			notifications.len() <= 10,
			"at most 10 budget notification rules are supported"
		);
		for n in notifications {
			anyhow::ensure!(
				(1..=100).contains(&n.threshold_percent),
				"notification thresholdPercent must be between 1 and 100"
			);
			anyhow::ensure!(
				!n.channels.is_empty() && n.channels.len() <= 10,
				"each notification must define between 1 and 10 channels"
			);
			for ch in &n.channels {
				let parsed = url::Url::parse(&ch.url)
					.map_err(|e| anyhow::anyhow!("invalid notification url: {e}"))?;
				anyhow::ensure!(
					matches!(parsed.scheme(), "http" | "https"),
					"notification url must use http or https"
				);
			}
		}
		Ok(())
	}

	#[allow(clippy::too_many_arguments)]
	pub fn evaluate(
		&self,
		budget_id: &str,
		budget_name: &str,
		subject: &str,
		used: Decimal,
		limit: Decimal,
		unit: BudgetLimitUnit,
		window_start: UnixDate,
		window_end: UnixDate,
		now: UnixDate,
		notifications: &[BudgetNotification],
	) -> Vec<ThresholdEvent> {
		if notifications.is_empty() || limit <= Decimal::ZERO {
			return Vec::new();
		}
		// Bound state size against high-cardinality long-running workloads.
		if self.fired.len() > 50_000 {
			self.fired.retain(|_, ts| now - *ts < chrono::TimeDelta::days(32));
		}
		let window_ms = window_start.timestamp_millis();
		let hundred = Decimal::from(100);
		let remaining = (limit - used).max(Decimal::ZERO);
		let mut events = Vec::new();
		for rule in notifications {
			if rule.threshold_percent == 0 || rule.threshold_percent > 100 || rule.channels.is_empty() {
				continue;
			}
			let threshold_amount = limit * Decimal::from(rule.threshold_percent) / hundred;
			if used < threshold_amount {
				continue;
			}
			let key = (budget_id.to_owned(), window_ms, rule.threshold_percent);
			if self.fired.insert(key, now).is_some() {
				continue;
			}
			events.push(ThresholdEvent {
				budget_id: budget_id.to_owned(),
				budget_name: budget_name.to_owned(),
				subject: subject.to_owned(),
				threshold_percent: rule.threshold_percent,
				used,
				limit,
				remaining,
				unit,
				window_start,
				window_end,
				triggered_at: now,
				channels: rule.channels.clone(),
			});
		}
		events
	}

	pub fn dispatch(&self, events: Vec<ThresholdEvent>, allowed_hosts: Arc<HashSet<String>>) {
		if events.is_empty() {
			return;
		}
		let stats = self.stats.clone();
		for event in events {
			for channel in event.channels.clone() {
				let event = event.clone();
				let stats = stats.clone();
				let allowed = allowed_hosts.clone();
				tokio::spawn(async move {
					if let Err(reason) = validate_destination(&channel.url, &allowed) {
						stats.blocked_destination.fetch_add(1, Ordering::Relaxed);
						tracing::warn!(
							target: "budget_notification",
							budget = %event.budget_name,
							threshold = event.threshold_percent,
							reason = %reason,
							"blocked budget notification destination"
						);
						return;
					}
					if let Err(err) = send_channel(&channel, &event).await {
						stats.failed.fetch_add(1, Ordering::Relaxed);
						tracing::warn!(
							target: "budget_notification",
							budget = %event.budget_name,
							threshold = event.threshold_percent,
							error = %err,
							"budget notification delivery failed"
						);
					} else {
						stats.delivered.fetch_add(1, Ordering::Relaxed);
					}
				});
			}
		}
	}
}

pub fn validate_destination(raw_url: &str, allowed_hosts: &HashSet<String>) -> Result<(), String> {
	let parsed = url::Url::parse(raw_url).map_err(|_| "invalid url".to_string())?;
	if parsed.scheme() != "https" && parsed.scheme() != "http" {
		return Err("unsupported scheme".to_string());
	}
	if !parsed.username().is_empty() || parsed.password().is_some() {
		return Err("credentials in notification url are not allowed".to_string());
	}
	let Some(host) = parsed.host_str() else {
		return Err("missing host".to_string());
	};
	let host_lower = host.trim_matches(['[', ']']).to_ascii_lowercase();
	if allowed_hosts.contains(&host_lower) {
		return Ok(());
	}
	if host_lower == "localhost"
		|| host_lower.ends_with(".localhost")
		|| host_lower.ends_with(".local")
		|| host_lower.ends_with(".internal")
	{
		return Err("local/internal host blocked".to_string());
	}
	if let Ok(ip) = host_lower.parse::<IpAddr>()
		&& is_restricted_ip(ip)
	{
		return Err("private or special-use IP address blocked".to_string());
	}
	Ok(())
}

fn is_restricted_ip(ip: IpAddr) -> bool {
	match ip {
		IpAddr::V4(v4) => {
			v4.is_loopback()
				|| v4.is_private()
				|| v4.is_link_local()
				|| v4.is_unspecified()
				|| v4.is_broadcast()
				|| v4.is_multicast()
				|| (v4.octets()[0] == 100 && (v4.octets()[1] & 0b1100_0000) == 64) // CGNAT 100.64.0.0/10
		},
		IpAddr::V6(v6) => {
			v6.is_loopback()
				|| v6.is_unspecified()
				|| v6.is_multicast()
				|| (v6.segments()[0] & 0xfe00) == 0xfc00 // ULA fc00::/7
				|| (v6.segments()[0] & 0xffc0) == 0xfe80 // link-local fe80::/10
		},
	}
}

pub fn build_payload(channel: &NotificationChannel, event: &ThresholdEvent) -> String {
	if let Some(template) = &channel.body {
		return template
			.replace("{{budget.name}}", &event.budget_name)
			.replace("{{budget.id}}", &event.budget_id)
			.replace("{{budget.subject}}", &event.subject)
			.replace("{{budget.used}}", &event.used.normalize().to_string())
			.replace("{{budget.limit}}", &event.limit.normalize().to_string())
			.replace(
				"{{budget.remaining}}",
				&event.remaining.normalize().to_string(),
			)
			.replace("{{budget.unit}}", event.unit.as_str())
			.replace(
				"{{budget.thresholdPercent}}",
				&event.threshold_percent.to_string(),
			);
	}
	match channel.channel_type {
		NotificationChannelType::Webhook => json!({
			"event": "budget.threshold_crossed",
			"budget_id": event.budget_id,
			"budget_name": event.budget_name,
			"subject": event.subject,
			"threshold_percent": event.threshold_percent,
			"used_amount": event.used.normalize().to_string(),
			"limit_amount": event.limit.normalize().to_string(),
			"remaining_amount": event.remaining.normalize().to_string(),
			"unit": event.unit.as_str(),
			"window_start": event.window_start.to_rfc3339(),
			"window_end": event.window_end.to_rfc3339(),
			"triggered_at": event.triggered_at.to_rfc3339(),
		})
		.to_string(),
		NotificationChannelType::Slack => json!({
			"text": format!(
				"Budget '{}' reached {}% threshold for {}: used {} / {} {} (remaining: {} {}).",
				event.budget_name,
				event.threshold_percent,
				event.subject,
				event.used.normalize(),
				event.limit.normalize(),
				event.unit.as_str(),
				event.remaining.normalize(),
				event.unit.as_str(),
			)
		})
		.to_string(),
	}
}

async fn send_channel(channel: &NotificationChannel, event: &ThresholdEvent) -> anyhow::Result<()> {
	let client = reqwest::Client::builder()
		.timeout(Duration::from_secs(5))
		.redirect(reqwest::redirect::Policy::none())
		.build()?;
	let payload = build_payload(channel, event);
	let mut req = client
		.post(&channel.url)
		.header("content-type", "application/json")
		.body(payload);
	for h in &channel.headers {
		if !h.name.starts_with(':') {
			req = req.header(&h.name, &h.value);
		}
	}
	let resp = req.send().await?;
	if !resp.status().is_success() {
		anyhow::bail!("unexpected notification HTTP status {}", resp.status().as_u16());
	}
	Ok(())
}

pub fn allowed_notification_hosts() -> HashSet<String> {
	std::env::var("AGENTGATEWAY_NOTIFICATION_ALLOWED_HOSTS")
		.unwrap_or_default()
		.split(',')
		.map(|s| s.trim().to_ascii_lowercase())
		.filter(|s| !s.is_empty())
		.collect()
}

pub fn now_utc() -> UnixDate {
	Utc::now()
}

#[cfg(test)]
mod tests {
	use super::*;

	fn sample_rule(pct: u8, kind: NotificationChannelType) -> BudgetNotification {
		BudgetNotification {
			threshold_percent: pct,
			channels: vec![NotificationChannel {
				channel_type: kind,
				url: "https://hooks.example.com/alerts".into(),
				name: None,
				headers: vec![],
				body: None,
				secret_ref: None,
			}],
		}
	}

	#[test]
	fn threshold_fires_once_per_subject_and_window() {
		let tracker = NotificationTracker::default();
		let rules = vec![
			sample_rule(80, NotificationChannelType::Webhook),
			sample_rule(100, NotificationChannelType::Slack),
		];
		let now = Utc::now();
		let w1_start = now;
		let w1_end = now + chrono::TimeDelta::hours(1);

		// Below 80% -> none
		let ev = tracker.evaluate(
			"b1", "monthly", "user=alice", Decimal::from(79), Decimal::from(100),
			BudgetLimitUnit::Usd, w1_start, w1_end, now, &rules,
		);
		assert!(ev.is_empty());

		// Crosses 80% -> fires 80% once
		let ev = tracker.evaluate(
			"b1", "monthly", "user=alice", Decimal::from(85), Decimal::from(100),
			BudgetLimitUnit::Usd, w1_start, w1_end, now, &rules,
		);
		assert_eq!(ev.len(), 1);
		assert_eq!(ev[0].threshold_percent, 80);
		assert_eq!(ev[0].remaining, Decimal::from(15));

		// Repeat in same window -> deduplicated
		let ev = tracker.evaluate(
			"b1", "monthly", "user=alice", Decimal::from(90), Decimal::from(100),
			BudgetLimitUnit::Usd, w1_start, w1_end, now, &rules,
		);
		assert!(ev.is_empty());

		// Different subject (b2) still fires 80%
		let ev = tracker.evaluate(
			"b2", "monthly", "user=bob", Decimal::from(82), Decimal::from(100),
			BudgetLimitUnit::Usd, w1_start, w1_end, now, &rules,
		);
		assert_eq!(ev.len(), 1);

		// Crosses 100% for alice -> fires only 100%
		let ev = tracker.evaluate(
			"b1", "monthly", "user=alice", Decimal::from(105), Decimal::from(100),
			BudgetLimitUnit::Usd, w1_start, w1_end, now, &rules,
		);
		assert_eq!(ev.len(), 1);
		assert_eq!(ev[0].threshold_percent, 100);
		assert_eq!(ev[0].remaining, Decimal::ZERO);

		// New window resets deduplication
		let w2_start = w1_end;
		let w2_end = w2_start + chrono::TimeDelta::hours(1);
		let ev = tracker.evaluate(
			"b1", "monthly", "user=alice", Decimal::from(80), Decimal::from(100),
			BudgetLimitUnit::Usd, w2_start, w2_end, w2_start, &rules,
		);
		assert_eq!(ev.len(), 1);
	}

	#[test]
	fn payload_formats_webhook_slack_and_custom_template() {
		let now = Utc::now();
		let event = ThresholdEvent {
			budget_id: "b1".into(),
			budget_name: "team-budget".into(),
			subject: "user=alice".into(),
			threshold_percent: 80,
			used: Decimal::from(85),
			limit: Decimal::from(100),
			remaining: Decimal::from(15),
			unit: BudgetLimitUnit::Usd,
			window_start: now,
			window_end: now + chrono::TimeDelta::hours(1),
			triggered_at: now,
			channels: vec![],
		};
		let webhook = sample_rule(80, NotificationChannelType::Webhook).channels.pop().unwrap();
		let w_json: serde_json::Value = serde_json::from_str(&build_payload(&webhook, &event)).unwrap();
		assert_eq!(w_json["budget_name"], "team-budget");
		assert_eq!(w_json["threshold_percent"], 80);
		assert_eq!(w_json["remaining_amount"], "15");
		assert_eq!(w_json["unit"], "USD");

		let slack = sample_rule(80, NotificationChannelType::Slack).channels.pop().unwrap();
		let s_json: serde_json::Value = serde_json::from_str(&build_payload(&slack, &event)).unwrap();
		assert!(s_json["text"].as_str().unwrap().contains("80%"));
		assert!(s_json["text"].as_str().unwrap().contains("remaining: 15 USD"));

		let mut custom = webhook;
		custom.body = Some(r#"{"msg":"{{budget.name}} {{budget.used}}/{{budget.limit}} ({{budget.thresholdPercent}}%)"}"#.into());
		let c_json: serde_json::Value = serde_json::from_str(&build_payload(&custom, &event)).unwrap();
		assert_eq!(c_json["msg"], "team-budget 85/100 (80%)");
	}

	#[test]
	fn destination_blocks_ssrf_unless_allowlisted() {
		let empty = HashSet::new();
		assert!(validate_destination("https://hooks.slack.com/services/T/B/X", &empty).is_ok());
		assert!(validate_destination("http://127.0.0.1:8080/hook", &empty).is_err());
		assert!(validate_destination("http://169.254.169.254/latest/meta-data", &empty).is_err());
		assert!(validate_destination("http://10.0.0.5/hook", &empty).is_err());
		assert!(validate_destination("http://localhost:9000/hook", &empty).is_err());
		assert!(validate_destination("https://user:pass@hooks.slack.com/x", &empty).is_err());

		let allow = HashSet::from(["127.0.0.1".to_string()]);
		assert!(validate_destination("http://127.0.0.1:8080/hook", &allow).is_ok());
	}
}
