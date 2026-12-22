use std::net::{IpAddr, Ipv4Addr};

use ::http::Method;
#[cfg(test)]
use assert_matches::assert_matches;
use divan::Bencher;
use serde_json::json;

use super::*;
use crate::cel::{RequestSnapshot, SourceContext};
use crate::http::authorization::PolicySet;
use crate::http::{Body, jwt};
use crate::mcp::{MCPInfo, ResourceId, ResourceType};

fn create_policy_set(policies: Vec<&str>) -> PolicySet {
	let mut policy_set = PolicySet::default();
	for p in policies.into_iter() {
		policy_set
			.allow
			.push(Arc::new(cel::Expression::new_strict(p).unwrap()));
	}
	policy_set
}

fn create_deny_policy_set(policies: Vec<&str>) -> PolicySet {
	let mut policy_set = PolicySet::default();
	for p in policies.into_iter() {
		policy_set
			.deny
			.push(Arc::new(cel::Expression::new_strict(p).unwrap()));
	}
	policy_set
}

fn tool_context(target: &str, name: &str) -> MCPInfo {
	MCPInfo::from(&ResourceType::Tool(ResourceId::new(
		target.to_string(),
		name.to_string(),
	)))
}

fn create_require_policy_set(policies: Vec<&str>) -> PolicySet {
	let mut policy_set = PolicySet::default();
	for p in policies.into_iter() {
		policy_set
			.require
			.push(Arc::new(cel::Expression::new_strict(p).unwrap()));
	}
	policy_set
}

#[test]
fn test_rbac_reject_exact_match() {
	let policies = vec![r#"mcp.tool.name == "increment" && jwt.user == "admin""#];
	let rbac = RuleSet::new(create_policy_set(policies));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac.clone()]);
	rs.register(&mut ctx);

	let req = req(json!({"sub": "1234567890"}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);

	assert_matches!(rs.validate(&exec), false);
}

#[test]
fn test_rbac_check_exact_match() {
	let policies = vec![r#"mcp.tool.name == "increment" && jwt.sub == "1234567890""#];
	let rbac = RuleSet::new(create_policy_set(policies));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac.clone()]);
	rs.register(&mut ctx);

	let req = req(json!({"sub": "1234567890"}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);

	assert_matches!(rs.validate(&exec), true);
}

#[test]
fn test_rbac_target() {
	let policies = vec![r#"mcp.tool.name == "increment" && mcp.tool.target == "server""#];
	let rbac = RuleSet::new(create_policy_set(policies));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac.clone()]);
	rs.register(&mut ctx);

	let req = req(json!({"sub": "1234567890"}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);

	assert_matches!(rs.validate(&exec), true);

	let mcp = tool_context("not-server", "increment");
	let exec_different_target = cel::Executor::new_mcp(req.as_ref(), &mcp);

	assert_matches!(rs.validate(&exec_different_target), false);
}

#[test]
fn test_rbac_check_contains_match() {
	let policies = vec![r#"mcp.tool.name == "increment" && jwt.groups == "admin""#];
	let rbac = RuleSet::new(create_policy_set(policies));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac.clone()]);
	rs.register(&mut ctx);

	let req = req(json!({"groups": "admin"}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);

	assert_matches!(rs.validate(&exec), true);
}

#[test]
fn test_rbac_check_nested_key_match() {
	let policies = vec![r#"mcp.tool.name == "increment" && jwt.user.role == "admin""#];
	let rbac = RuleSet::new(create_policy_set(policies));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac.clone()]);
	rs.register(&mut ctx);

	let req = req(json!({"user": {"role": "admin"}}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);

	assert_matches!(rs.validate(&exec), true);
}

#[test]
fn test_rbac_check_array_contains_match() {
	let policies = vec![r#"mcp.tool.name == "increment" && jwt.roles.contains("admin")"#];
	let rbac = RuleSet::new(create_policy_set(policies));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac.clone()]);
	rs.register(&mut ctx);

	let req = req(json!({"roles": ["user", "admin", "developer"]}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);

	assert_matches!(rs.validate(&exec), true);
}

#[test]
fn test_deny_only_non_matching_allows() {
	// A deny-only policy targeting "increment" should allow other tools
	let deny_policies = vec![r#"mcp.tool.name == "increment""#];
	let rbac = RuleSet::new(create_deny_policy_set(deny_policies));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac.clone()]);
	rs.register(&mut ctx);

	let req = req(json!({"sub": "1234567890"}));
	let mcp = tool_context("server", "decrement");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);

	// "decrement" does not match the deny rule, so it should be allowed
	assert_matches!(rs.validate(&exec), true);
}

#[test]
fn test_deny_only_matching_denies() {
	// A deny-only policy targeting "increment" should deny that tool
	let deny_policies = vec![r#"mcp.tool.name == "increment""#];
	let rbac = RuleSet::new(create_deny_policy_set(deny_policies));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac.clone()]);
	rs.register(&mut ctx);

	let req = req(json!({"sub": "1234567890"}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);

	assert_matches!(rs.validate(&exec), false);
}

#[test]
fn test_network_authorization_allows_source_cidr() {
	let rule_set = RuleSet::new(create_policy_set(vec![
		r#"cidr("10.0.0.0/8").containsIP(source.address)"#,
	]));
	let network_authz = NetworkAuthorizationSet::new(vec![rule_set].into());
	let source = SourceContext {
		address: IpAddr::V4(Ipv4Addr::new(10, 1, 2, 3)),
		port: 15000,
		raw_address: IpAddr::V4(Ipv4Addr::new(10, 1, 2, 3)),
		raw_port: 15000,
		tls_info: None,
		tls_handshake: None,
		unverified_workload: None,
		connect_headers: http::HeaderMap::new(),
	};

	assert_matches!(
		network_authz.apply(&cel::Executor::new_source(&source)),
		Ok(())
	);
}

#[test]
fn test_network_authorization_deny_takes_precedence() {
	let allow = RuleSet::new(create_policy_set(vec![
		r#"cidr("10.0.0.0/8").containsIP(source.address)"#,
	]));
	let deny = RuleSet::new(create_deny_policy_set(vec![
		r#"cidr("10.1.0.0/16").containsIP(source.address)"#,
	]));
	let network_authz = NetworkAuthorizationSet::new(vec![allow, deny].into());
	let source = SourceContext {
		address: IpAddr::V4(Ipv4Addr::new(10, 1, 2, 3)),
		port: 15000,
		raw_address: IpAddr::V4(Ipv4Addr::new(10, 1, 2, 3)),
		raw_port: 15000,
		tls_info: None,
		tls_handshake: None,
		unverified_workload: None,
		connect_headers: http::HeaderMap::new(),
	};

	assert_matches!(
		network_authz.apply(&cel::Executor::new_source(&source)),
		Err(_)
	);
}

#[test]
fn test_stacked_deny_policies() {
	// Two deny-only RuleSets: one denies "increment", another denies "decrement"
	// Other tools should still be allowed
	let rbac1 = RuleSet::new(create_deny_policy_set(vec![
		r#"mcp.tool.name == "increment""#,
	]));
	let rbac2 = RuleSet::new(create_deny_policy_set(vec![
		r#"mcp.tool.name == "decrement""#,
	]));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac1, rbac2]);
	rs.register(&mut ctx);

	let req = req(json!({"sub": "1234567890"}));

	// "increment" is denied by first policy
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), false);

	// "decrement" is denied by second policy
	let mcp = tool_context("server", "decrement");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), false);

	// "echo" is not denied by either policy, so it should be allowed
	let mcp = tool_context("server", "echo");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), true);
}

#[test]
fn test_mixed_allow_deny_default_deny() {
	// When both allow and deny rules exist, unmatched resources default to deny
	let policy_set = PolicySet::new(
		vec![Arc::new(
			cel::Expression::new_strict(r#"mcp.tool.name == "allowed_tool""#).unwrap(),
		)],
		vec![Arc::new(
			cel::Expression::new_strict(r#"mcp.tool.name == "denied_tool""#).unwrap(),
		)],
		vec![],
	);
	let rbac = RuleSet::new(policy_set);
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac]);
	rs.register(&mut ctx);

	let req = req(json!({"sub": "1234567890"}));

	// "allowed_tool" matches allow rule → allowed
	let mcp = tool_context("server", "allowed_tool");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), true);

	// "denied_tool" matches deny rule → denied (deny takes precedence)
	let mcp = tool_context("server", "denied_tool");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), false);

	// "other_tool" matches neither → denied (allowlist semantics when allow rules exist)
	let mcp = tool_context("server", "other_tool");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), false);
}

#[test]
fn test_rbac_mcp_context_is_identity_only() {
	let req = req(json!({"sub": "1234567890"}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);
	let expr = cel::Expression::new_strict(
		r#"mcp.tool.name == "increment" && !has(mcp.tool.arguments) && !has(mcp.tool.result) && !has(mcp.tool.error)"#,
	)
	.unwrap();

	assert!(exec.eval_bool(&expr));
}

#[test]
fn test_require_only_matching_allows() {
	let require_policies = vec![r#"mcp.tool.name == "increment""#];
	let rbac = RuleSet::new(create_require_policy_set(require_policies));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac]);
	rs.register(&mut ctx);

	let req = req(json!({"sub": "1234567890"}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);

	assert_matches!(rs.validate(&exec), true);
}

#[test]
fn test_require_only_non_matching_denies() {
	let require_policies = vec![r#"mcp.tool.name == "increment""#];
	let rbac = RuleSet::new(create_require_policy_set(require_policies));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac]);
	rs.register(&mut ctx);

	let req = req(json!({"sub": "1234567890"}));
	let mcp = tool_context("server", "decrement");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);

	assert_matches!(rs.validate(&exec), false);
}

#[test]
fn test_all_require_rule_sets_must_pass() {
	let require_increment = RuleSet::new(create_require_policy_set(vec![
		r#"mcp.tool.name == "increment""#,
	]));
	let require_admin = RuleSet::new(create_require_policy_set(vec![r#"jwt.role == "admin""#]));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![require_increment, require_admin]);
	rs.register(&mut ctx);

	let admin_req = req(json!({"role": "admin"}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(admin_req.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), true);

	let user_req = req(json!({"role": "user"}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(user_req.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), false);
}

#[test]
fn test_require_is_not_sufficient_when_allow_rules_exist() {
	let require_increment = RuleSet::new(create_require_policy_set(vec![
		r#"mcp.tool.name == "increment""#,
	]));
	let allow_admin = RuleSet::new(create_policy_set(vec![r#"jwt.role == "admin""#]));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![require_increment, allow_admin]);
	rs.register(&mut ctx);

	let user_req = req(json!({"role": "user"}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(user_req.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), false);

	let admin_req = req(json!({"role": "admin"}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(admin_req.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), true);
}

#[test]
fn test_require_act_chain_denies_bad_deep_actor_despite_allow() {
	let require_act_chain = RuleSet::new(create_require_policy_set(vec![
		r#"has(jwt.act) && jwt.act.recurse("act").all(a, a.sub in ["agent-a", "agent-b"])"#,
	]));
	let allow_user = RuleSet::new(create_policy_set(vec![r#"jwt.sub == "user""#]));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![require_act_chain, allow_user]);
	rs.register(&mut ctx);
	let mcp = tool_context("server", "increment");

	let allowed = req(json!({
		"sub": "user",
		"act": {"sub": "agent-a", "act": {"sub": "agent-b"}},
	}));
	let exec = cel::Executor::new_mcp(allowed.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), true);

	let bad_deep_actor = req(json!({
		"sub": "user",
		"act": {"sub": "agent-a", "act": {"sub": "agent-b", "act": {"sub": "rogue"}}},
	}));
	let exec = cel::Executor::new_mcp(bad_deep_actor.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), false);

	let malformed = req(json!({"sub": "user", "act": "agent-a"}));
	let exec = cel::Executor::new_mcp(malformed.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), false);

	let no_delegation = req(json!({"sub": "user"}));
	let exec = cel::Executor::new_mcp(no_delegation.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), false);

	let empty_actor = req(json!({"sub": "user", "act": {}}));
	let exec = cel::Executor::new_mcp(empty_actor.as_ref(), &mcp);
	assert_matches!(rs.validate(&exec), false);
}

#[divan::bench]
fn bench(b: Bencher) {
	let policies = vec![r#"mcp.tool.name == "increment" && jwt.user.role == "admin""#];
	let rbac = RuleSet::new(create_policy_set(policies));
	let mut ctx = ContextBuilder::new();
	let rs = RuleSets::from(vec![rbac.clone()]);
	rs.register(&mut ctx);
	let req = req(json!({"role": "admin"}));
	let mcp = tool_context("server", "increment");
	let exec = cel::Executor::new_mcp(req.as_ref(), &mcp);
	b.bench(|| {
		rs.validate(&exec);
	});
}

fn req(claims: serde_json::Value) -> Option<RequestSnapshot> {
	let mut req = ::http::Request::builder()
		.method(Method::POST)
		.uri("http://example.com/mcp")
		.body(Body::empty())
		.unwrap();
	let serde_json::Value::Object(claims) = claims else {
		unreachable!()
	};
	req.extensions_mut().insert(jwt::Claims {
		inner: claims,
		jwt: Default::default(),
	});

	Some(cel::snapshot_request(&mut req, true))
}

#[tokio::test]
async fn file_roles_are_bound_to_each_http_and_mcp_policy_snapshot() {
	const CONFIG: &str = r#"
config:
  standardAttributes:
    groups: jwt.groups
roleBindings:
- roles: [staff, tools]
  subjects:
  - {user: alice, groups: finance}
  - {group: ops}
- roles: [signed-in]
  subjects: [{user: "*"}]
"#;
	async fn make(source: &str, rule: &str) -> RuleSets {
		crate::roles::with_file(source, async {
			let r: RuleSet = serde_json::from_value(json!({"rules":[rule]}))?;
			Ok(RuleSets::from(vec![r]))
		})
		.await
		.unwrap()
	}
	let check = r#"ent.has_role("other", "staff") && ent.has_role("signed-in") && !ent.has_role()"#;
	let http = make(CONFIG, check).await;
	let mcp = make(
		CONFIG,
		r#"ent.has_role("tools") && mcp.tool.name == "echo""#,
	)
	.await;
	let revoked = make("roleBindings: []", check).await;
	let alice = req(json!({"sub":"alice","groups":["help","finance"]}));
	let alice_http = Executor::new_request_snapshot(alice.as_ref());
	assert!(http.validate(&alice_http));
	assert!(!revoked.validate(&alice_http));
	let echo = tool_context("server", "echo");
	let private = tool_context("server", "private");
	assert!(mcp.validate(&Executor::new_mcp(alice.as_ref(), &echo)));
	assert!(!mcp.validate(&Executor::new_mcp(alice.as_ref(), &private)));
	for claims in [
		json!({"sub":"bob","groups":["finance","ops"]}),
		json!({"sub":"alice"}),
		json!({"groups":["ops"]}),
	] {
		let other = req(claims);
		assert!(!http.validate(&Executor::new_request_snapshot(other.as_ref())));
	}
	let ops = req(json!({"sub":"bob","groups":["ops"]}));
	assert!(http.validate(&Executor::new_request_snapshot(ops.as_ref())));
}

#[tokio::test]
async fn constant_dimensions_cannot_grant_anonymous_traffic_roles() {
	let config = r#"
config:
  standardAttributes:
    tier: "'shared'"
roleBindings:
- roles: [staff]
  subjects: [{tier: shared}]
"#;
	let rules = crate::roles::with_file(config, async {
		let rule: RuleSet = serde_json::from_value(json!({"rules":["ent.has_role('staff')"]}))?;
		Ok(RuleSets::from(vec![rule]))
	})
	.await
	.unwrap();
	let mut request = ::http::Request::new(Body::empty());
	let mut source: SourceContext = serde_json::from_value(json!({"address":"10.0.0.1"})).unwrap();
	source.tls_info = Some(Default::default());
	request.extensions_mut().insert(source.clone());
	let echo = tool_context("server", "echo");
	let check = |request: &mut crate::http::Request, allowed| {
		assert_eq!(rules.validate(&Executor::new_request(request)), allowed);
		let snapshot = cel::snapshot_request(request, false);
		assert_eq!(
			rules.validate(&Executor::new_mcp(Some(&snapshot), &echo)),
			allowed
		);
	};
	check(&mut request, false);
	request
		.extensions_mut()
		.insert(crate::http::basicauth::Claims {
			username: "alice".into(),
		});
	check(&mut request, true);
	request
		.extensions_mut()
		.remove::<crate::http::basicauth::Claims>();
	source.tls_info.as_mut().unwrap().certificate = Some("test-client".into());
	request.extensions_mut().insert(source);
	check(&mut request, true);
}
