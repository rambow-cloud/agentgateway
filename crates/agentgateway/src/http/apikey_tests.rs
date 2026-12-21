use super::*;

#[test]
fn test_apikey_equality() {
	// APIKey equality must use a constant-time comparison (subtle::ConstantTimeEq): the gateway
	// compares attacker-controlled keys against configured secrets, and a short-circuiting
	// comparison would let an attacker recover a key byte-by-byte via response timing.
	// These assertions verify the constant-time implementation is behaviorally correct.
	assert_eq!(APIKey::new("test-api-key"), APIKey::new("test-api-key"));
	// Same length, differing only in the last byte
	assert_ne!(APIKey::new("test-api-key"), APIKey::new("test-api-kez"));
	// Matching prefix but different length
	assert_ne!(APIKey::new("test-api-key"), APIKey::new("test-api"));
	assert_ne!(APIKey::new(""), APIKey::new("test-api-key"));

	// Hash must stay consistent with PartialEq to keep the HashMap<APIKey, _> invariant
	let mut map = HashMap::new();
	map.insert(APIKey::new("test-api-key"), ());
	assert!(map.contains_key(&APIKey::new("test-api-key")));
	assert!(!map.contains_key(&APIKey::new("other-key")));
}

#[tokio::test]
async fn shared_api_keys_are_reused_and_reject_local_conflicts() {
	let globals = CompiledAPIKeys::global(
		serde_json::from_value(serde_json::json!([
			{"keyHash": APIKeyHash::from_raw_key("shared"), "metadata": {"name": "global"}}
		]))
		.unwrap(),
	)
	.unwrap();
	let policy = |keys| {
		serde_json::from_value::<LocalAPIKeys>(serde_json::json!({
			"mode": "strict", "keys": keys
		}))
		.unwrap()
		.compile_with_globals(&globals)
	};
	let auth = policy(serde_json::json!([
		{"key": "local", "metadata": {"name": "first"}},
		{"key": "local", "metadata": {"name": "last"}}
	]))
	.unwrap();
	assert!(Arc::ptr_eq(&auth.globals, &globals.users));
	for (key, name) in [("shared", "global"), ("local", "last")] {
		let mut req = ::http::Request::builder()
			.header("authorization", format!("Bearer {key}"))
			.body(crate::http::Body::empty())
			.unwrap();
		let matched = auth.verify(&mut req).await.unwrap().unwrap();
		assert_eq!(matched.claims.metadata["name"], name);
	}
	let err = policy(serde_json::json!([{"key": "shared"}])).unwrap_err();
	assert!(err.to_string().contains("duplicates a global API key"));
}

#[test]
fn test_allowed_models_matching() {
	let cases: &[(&str, Option<&[&str]>, &str, bool)] = &[
		("omitted allows all", None, "gpt-4o", true),
		("empty denies all", Some(&[]), "gpt-4o", false),
		("exact match", Some(&["gpt-4o"]), "gpt-4o", true),
		("exact mismatch", Some(&["gpt-4o"]), "gpt-4.1", false),
		("prefix match", Some(&["openai/*"]), "openai/gpt-4o", true),
		(
			"prefix mismatch",
			Some(&["openai/*"]),
			"anthropic/claude",
			false,
		),
		("suffix match", Some(&["*-latest"]), "gpt-4-latest", true),
		(
			"suffix mismatch",
			Some(&["*-latest"]),
			"gpt-4-preview",
			false,
		),
		("all wildcard", Some(&["*"]), "any/model", true),
		(
			"any pattern may match",
			Some(&["gpt-4o", "anthropic/*"]),
			"anthropic/claude",
			true,
		),
		(
			"matching is case sensitive",
			Some(&["GPT-*"]),
			"gpt-4o",
			false,
		),
	];

	for (name, patterns, model, want) in cases {
		let allowed = AllowedModels::compile(
			patterns.map(|patterns| patterns.iter().map(|pattern| pattern.to_string()).collect()),
		)
		.unwrap();
		assert_eq!(allowed.allows(model), *want, "{name}");
	}
}

#[test]
fn test_allowed_models_discovery_intersections() {
	#[allow(clippy::type_complexity)]
	let cases: &[(&str, Option<&[&str]>, &str, &[&str])] = &[
		(
			"omitted preserves configured pattern",
			None,
			"provider/*",
			&["provider/*"],
		),
		("empty discovers nothing", Some(&[]), "provider/*", &[]),
		(
			"exact model is advertised through configured pattern",
			Some(&["provider/model"]),
			"provider/*",
			&["provider/model"],
		),
		(
			"nonmatching exact is hidden",
			Some(&["other/model"]),
			"provider/*",
			&[],
		),
		(
			"disjoint prefixes are hidden",
			Some(&["other/*"]),
			"provider/*",
			&[],
		),
		(
			"disjoint suffixes are hidden",
			Some(&["*-preview"]),
			"*-latest",
			&[],
		),
		(
			"narrower allowed pattern includes configured pattern",
			Some(&["provider/gpt-*"]),
			"provider/*",
			&["provider/*"],
		),
		(
			"narrower configured pattern is preserved",
			Some(&["provider/*"]),
			"provider/gpt-*",
			&["provider/gpt-*"],
		),
		(
			"overlapping prefix and suffix include configured pattern",
			Some(&["provider/*"]),
			"*-latest",
			&["*-latest"],
		),
		(
			"multiple exact models are advertised and deduplicated",
			Some(&["provider/one", "provider/two", "provider/one"]),
			"provider/*",
			&["provider/one", "provider/two"],
		),
		(
			"concrete configured models are filtered",
			Some(&["provider/*"]),
			"other/model",
			&[],
		),
	];

	for (name, patterns, configured, want) in cases {
		let allowed = AllowedModels::compile(
			patterns.map(|patterns| patterns.iter().map(|pattern| pattern.to_string()).collect()),
		)
		.unwrap();
		let policy = ModelAccessPolicy {
			allowed_models: allowed,
		};
		assert_eq!(
			discoverable_models(Some(&policy), configured).collect::<Vec<_>>(),
			*want,
			"{name}"
		);
	}
}

#[test]
fn test_allowed_models_rejects_invalid_patterns() {
	let cases = [
		(vec![""], "empty model name"),
		(vec!["provider/*/model"], "at the beginning or end"),
		(vec!["**"], "at most one wildcard"),
		(vec!["*", "provider/model"], "cannot combine '*'"),
	];

	for (patterns, want) in cases {
		let err =
			AllowedModels::compile(Some(patterns.into_iter().map(str::to_string).collect())).unwrap_err();
		assert!(
			err.to_string().contains(want),
			"error {err:?} did not contain {want:?}"
		);
	}
}

#[tokio::test]
async fn test_apikey_query_parameter_extracts_and_strips() {
	let auth = APIKeyAuthentication::new(
		[(APIKey::new("test-api-key"), serde_json::Value::Null)],
		Mode::Strict,
		AuthorizationLocation::QueryParameter {
			name: "api_key".into(),
		},
	);

	let mut req = ::http::Request::builder()
		.uri("http://example.com/data?api_key=test-api-key&keep=yes")
		.body(crate::http::Body::empty())
		.unwrap();

	let _ = crate::test_helpers::test_policy(&auth, &mut req)
		.await
		.expect("api key should validate");

	assert_eq!(req.uri().to_string(), "http://example.com/data?keep=yes");
	assert!(req.extensions().get::<Claims>().is_some());
}

#[tokio::test]
async fn test_apikey_cookie_extracts_and_strips() {
	let auth = APIKeyAuthentication::new(
		[(APIKey::new("test-api-key"), serde_json::Value::Null)],
		Mode::Strict,
		AuthorizationLocation::Cookie {
			name: "api_key".into(),
		},
	);

	let mut req = ::http::Request::builder()
		.uri("http://example.com/data")
		.header("cookie", "keep=yes; api_key=test-api-key")
		.body(crate::http::Body::empty())
		.unwrap();

	let _ = crate::test_helpers::test_policy(&auth, &mut req)
		.await
		.expect("api key should validate");

	assert_eq!(
		req.headers().get("cookie").unwrap().to_str().unwrap(),
		"keep=yes"
	);
	assert!(req.extensions().get::<Claims>().is_some());
}

#[tokio::test]
async fn test_apikey_sha256_extracts_and_strips() {
	let local: LocalAPIKeys = serde_json::from_value(serde_json::json!({
		"keys": [
			{
				"keyHash": "sha256:4C806362B613F7496ABF284146EFD31DA90E4B16169FE001841CA17290F427C4",
				"metadata": {"group": "eng"}
			},
			{
				"key": "plaintext-api-key",
				"metadata": {"group": "sales"}
			}
		],
		"mode": "strict"
	}))
	.expect("mixed API key config should deserialize");
	let auth = local.into();

	let mut req = ::http::Request::builder()
		.header(crate::http::header::AUTHORIZATION, "Bearer test-api-key")
		.body(crate::http::Body::empty())
		.unwrap();

	let _ = crate::test_helpers::test_policy(&auth, &mut req)
		.await
		.expect("hashed API key should validate");

	let claims = req
		.extensions()
		.get::<Claims>()
		.expect("claims should be inserted");
	assert_eq!(claims.metadata["group"], "eng");
	let expr = crate::cel::Expression::new_strict("apiKey.key.unredacted()").unwrap();
	assert_eq!(
		crate::cel::Executor::new_request(&req)
			.eval(&expr)
			.unwrap()
			.json()
			.unwrap(),
		serde_json::json!("test-api-key")
	);
	assert!(
		req
			.headers()
			.get(crate::http::header::AUTHORIZATION)
			.is_none()
	);

	let mut req = ::http::Request::builder()
		.header(
			crate::http::header::AUTHORIZATION,
			"Bearer plaintext-api-key",
		)
		.body(crate::http::Body::empty())
		.unwrap();

	let _ = crate::test_helpers::test_policy(&auth, &mut req)
		.await
		.expect("plaintext API key should validate");

	let claims = req
		.extensions()
		.get::<Claims>()
		.expect("claims should be inserted");
	assert_eq!(claims.metadata["group"], "sales");
	let expr = crate::cel::Expression::new_strict("apiKey.key.unredacted()").unwrap();
	assert_eq!(
		crate::cel::Executor::new_request(&req)
			.eval(&expr)
			.unwrap()
			.json()
			.unwrap(),
		serde_json::json!("plaintext-api-key")
	);
	assert!(
		req
			.headers()
			.get(crate::http::header::AUTHORIZATION)
			.is_none()
	);
}

#[test]
fn test_apikey_sha256_serializes_with_prefix() {
	let hash: APIKeyHash = serde_json::from_value(serde_json::json!(
		"sha256:4C806362B613F7496ABF284146EFD31DA90E4B16169FE001841CA17290F427C4"
	))
	.expect("sha256 API key hash should deserialize");

	assert_eq!(
		serde_json::to_value(hash).expect("sha256 API key hash should serialize"),
		serde_json::json!("sha256:4c806362b613f7496abf284146efd31da90e4b16169fe001841ca17290f427c4")
	);
}

#[tokio::test]
async fn test_apikey_sha256_rejects_invalid_key() {
	let local: LocalAPIKeys = serde_json::from_value(serde_json::json!({
		"keys": [{
			"keyHash": "sha256:4c806362b613f7496abf284146efd31da90e4b16169fe001841ca17290f427c4"
		}],
		"mode": "strict"
	}))
	.expect("sha256 API key config should deserialize");
	let auth = local.into();

	let mut req = ::http::Request::builder()
		.header(crate::http::header::AUTHORIZATION, "Bearer invalid-api-key")
		.body(crate::http::Body::empty())
		.unwrap();

	let err = crate::test_helpers::test_policy(&auth, &mut req)
		.await
		.expect_err("invalid API key should be rejected");

	assert!(matches!(
		err,
		ProxyError::APIKeyAuthenticationFailure(Error::InvalidCredentials)
	));
}

#[tokio::test]
async fn test_apikey_permissive_no_key_ok() {
	let auth = APIKeyAuthentication::new(
		[(APIKey::new("test-api-key"), serde_json::Value::Null)],
		Mode::Permissive,
		AuthorizationLocation::bearer_header(),
	);

	let mut req = crate::http::Request::new(crate::http::Body::empty());

	let _ = crate::test_helpers::test_policy(&auth, &mut req)
		.await
		.expect("missing API key should be allowed in permissive mode");

	assert!(req.extensions().get::<Claims>().is_none());
}

#[tokio::test]
async fn test_apikey_permissive_invalid_key_ok_and_keeps_header() {
	let auth = APIKeyAuthentication::new(
		[(APIKey::new("test-api-key"), serde_json::Value::Null)],
		Mode::Permissive,
		AuthorizationLocation::bearer_header(),
	);

	let mut req = ::http::Request::builder()
		.header(crate::http::header::AUTHORIZATION, "Bearer invalid-api-key")
		.body(crate::http::Body::empty())
		.unwrap();

	let _ = crate::test_helpers::test_policy(&auth, &mut req)
		.await
		.expect("invalid API key should be allowed in permissive mode");

	assert!(
		req
			.headers()
			.get(crate::http::header::AUTHORIZATION)
			.is_some()
	);
	assert!(req.extensions().get::<Claims>().is_none());
}

#[tokio::test]
async fn test_apikey_permissive_valid_key_inserts_claims_and_removes_header() {
	let auth = APIKeyAuthentication::new(
		[(APIKey::new("test-api-key"), serde_json::Value::Null)],
		Mode::Permissive,
		AuthorizationLocation::bearer_header(),
	);

	let mut req = ::http::Request::builder()
		.header(crate::http::header::AUTHORIZATION, "Bearer test-api-key")
		.body(crate::http::Body::empty())
		.unwrap();

	let _ = crate::test_helpers::test_policy(&auth, &mut req)
		.await
		.expect("valid API key should validate in permissive mode");

	assert!(
		req
			.headers()
			.get(crate::http::header::AUTHORIZATION)
			.is_none()
	);
	assert!(req.extensions().get::<Claims>().is_some());
}

#[test]
fn offline_rbac_checks_scopes_without_granting_access() {
	use serde_json::json;
	let scope = json!({"organization":"a","workspace":"eng","user":"alice"});
	let check = |key: serde_json::Value| -> anyhow::Result<APIKeyAuthentication> {
		let mut keys: LocalAPIKeys = serde_json::from_value(json!({"mode":"strict","keys":[key]}))?;
		keys.preflight_scopes()?;
		keys.compile_with_globals(&CompiledAPIKeys::global(vec![])?)
	};
	assert!(check(json!({"key":"test"})).is_err());
	assert!(
		check(json!({"key":"test","scope":{"organization":"a","workspace":"","user":"alice"}}))
			.is_err()
	);
	let auth = check(json!({"key":"test","scope":scope})).unwrap();
	assert!(
		!auth
			.users
			.values()
			.next()
			.unwrap()
			.allowed_models
			.allows("team/fast")
	);
}

fn tenant_policy(keys: serde_json::Value, mode: &str) -> anyhow::Result<APIKeyAuthentication> {
	let mut local: LocalAPIKeys =
		serde_json::from_value(serde_json::json!({"keys":keys, "mode":mode}))?;
	let tenancy: LLMTenancy = serde_json::from_value(serde_json::json!({
		"organizations": [{
			"id": "acme", "allowedModels": ["gpt-*"],
			"workspaces": [{
				"id":"dev", "allowedModels":["*-small"],
				"users":[
					{"id":"alice", "allowedModels":["gpt-a-small", "gpt-b-small", "gpt-large", "other-small"]},
					{"id":"bob", "allowedModels":[]},
										{"id":"expired","allowedModels":["gpt-a-small"],"expiresAt":1}
				]
			}]
		}]
	}))?;
	tenancy.attach(&mut local)?;
	let globals = CompiledAPIKeys::global(serde_json::from_value(
		serde_json::json!([{"key":"global"}]),
	)?)?;
	local.compile_with_globals(&globals)
}

#[tokio::test]
async fn scoped_key_uses_verified_membership_and_intersects_all_grants() {
	use serde_json::json;
	let scope = json!({"organization":"acme","workspace":"dev","user":"alice"});
	let auth = tenant_policy(json!([
		{"keyHash": APIKeyHash::from_raw_key("personal"), "scope":scope, "metadata":{"name":"laptop"}, "allowedModels":["gpt-a*", "other-*", "gpt-large"]},
		{"key":"old", "scope":{"organization":"acme","workspace":"dev","user":"expired"}},
        {"key":"revoked", "scope":{"organization":"acme","workspace":"dev","user":"bob"}}
	]), "strict").unwrap();
	let request = |key: &str| {
		::http::Request::builder()
			.header("authorization", format!("Bearer {key}"))
			.header("x-organization", "other")
			.header("x-workspace", "admin")
			.header("x-user", "bob")
			.body(crate::http::Body::empty())
			.unwrap()
	};
	let mut req = request("personal");
	let _ = crate::test_helpers::test_policy(&auth, &mut req)
		.await
		.unwrap();
	let claims = req.extensions().get::<Claims>().unwrap();
	assert_eq!(claims.metadata["tenant"], scope);
	assert_eq!(claims.metadata["agentgateway.dev/owner"], "alice");
	assert_eq!(claims.metadata["name"], "laptop");
	let access = req.extensions().get::<ModelAccessPolicy>().unwrap();
	assert!(access.allows("gpt-a-small"));
	for denied in [
		"other-small",
		"gpt-large",
		"gpt-a-hidden-small",
		"gpt-b-small",
	] {
		assert!(!access.allows(denied), "{denied}");
	}
	assert_eq!(
		discoverable_models(Some(access), "*").collect::<Vec<_>>(),
		["gpt-a-small"]
	);
	let revoked = auth.verify(&mut request("revoked")).await.unwrap().unwrap();
	assert!(!revoked.model_access.allows("gpt-a-small"));
	for key in ["global", "unknown", "old"] {
		assert!(auth.verify(&mut request(key)).await.is_err());
	}
}

#[test]
fn scoped_keys_reject_ambiguous_or_missing_memberships() {
	use serde_json::json;
	let scope = json!({"organization":"acme","workspace":"dev","user":"alice"});
	let key = json!({"key":"personal","scope":scope});
	for mode in ["optional", "permissive"] {
		assert!(tenant_policy(json!([key]), mode).is_err());
	}
	for field in ["organization", "workspace", "user"] {
		let mut invalid = key.clone();
		invalid["scope"][field] = json!("unknown");
		assert!(tenant_policy(json!([invalid]), "strict").is_err());
	}
	for keys in [
		json!([{"key":"unbound"}]),
		json!([key, {"keyHash":APIKeyHash::from_raw_key("personal"),"scope":{"organization":"acme","workspace":"dev","user":"bob"}}]),
		json!([{"key":"personal","scope":scope,"metadata":{"tenant":{"user":"bob"}}}]),
	] {
		assert!(tenant_policy(keys, "strict").is_err());
	}
	let unscoped: LocalAPIKeys =
		serde_json::from_value(json!({"keys":[key],"mode":"strict"})).unwrap();
	assert!(unscoped.compile().is_err());
}

#[test]
fn tenancy_requires_unique_ids_and_concrete_user_grants() {
	use serde_json::json;
	let user = json!({"id":"alice", "allowedModels":["a"]});
	let workspace = json!({"id":"dev", "allowedModels":["*"], "users":[user]});
	let org = json!({"id":"acme", "allowedModels":["*"], "workspaces":[workspace]});
	for (path, replacement) in [
		("/organizations", json!([org, org])),
		("/organizations/0/workspaces", json!([workspace, workspace])),
		("/organizations/0/workspaces/0/users", json!([user, user])),
		("/organizations/0/workspaces/0/users/0/id", json!(" ")),
		(
			"/organizations/0/workspaces/0/users/0/allowedModels",
			json!(["*"]),
		),
	] {
		let mut value = json!({"organizations":[org]});
		*value.pointer_mut(path).unwrap() = replacement;
		let tenancy: LLMTenancy = serde_json::from_value(value).unwrap();
		let mut keys = serde_json::from_value(json!({"mode":"strict","keys":[]})).unwrap();
		assert!(tenancy.attach(&mut keys).is_err(), "{path}");
	}
}
