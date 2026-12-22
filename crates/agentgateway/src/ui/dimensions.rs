//! Adapt config.standardAttributes to the shared dimensions editor. The
//! ordered scope hierarchy and display names exist only on Kubernetes.
use super::*;
use crate::config::{DEFAULT_UI_GROUP_ATTRIBUTE, DEFAULT_UI_USER_ATTRIBUTE};
use serde::Deserialize;
use serde_json::json;

const SCOPES: [(&str, &str); 2] = [
	("group", DEFAULT_UI_GROUP_ATTRIBUTE),
	("user", DEFAULT_UI_USER_ATTRIBUTE),
];

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct Definition {
	hierarchy: Vec<Field>,
	attributes: Vec<Field>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Field {
	id: String,
	expression: String,
}

fn revision(source: &str) -> String {
	hex::encode(crate::crypto::digest::sha256(source.as_bytes()))
}

fn invalid(message: &str) -> ErrorResponse {
	ErrorResponse::Status(StatusCode::UNPROCESSABLE_ENTITY, message.into())
}

fn editable(app: &App, config: &Value, auth: &AuthorizationContext) -> bool {
	app.ensure_file_writable().is_ok()
		&& config_file_path(app).is_ok()
		&& app.state.fleet.is_none()
		&& !(app.state.storage.mode == ConfigStoreMode::Hybrid && config.get("roleBindings").is_some())
		&& auth
			.permissions
			.as_ref()
			.is_none_or(|p| p.allows("config", management::Access::Manage, None, None))
}

fn project(source: &str, config: &Value, editable: bool) -> Result<Json<Value>, ErrorResponse> {
	let mut values = match config.pointer("/config/standardAttributes") {
		Some(Value::Object(map)) => map.clone(),
		None | Some(Value::Null) => Default::default(),
		_ => return Err(invalid("Invalid standard attributes")),
	};
	let hierarchy = SCOPES.map(|(id, default)| {
		let expression = values.remove(id);
		json!({"id":id,"expression":expression.as_ref().and_then(Value::as_str).unwrap_or(default)})
	});
	let mut attributes = vec![];
	for (key, value) in values {
		if key == "session" && value.is_null() {
			continue;
		}
		let expr = value
			.as_str()
			.ok_or_else(|| invalid("Invalid standard attribute expression"))?;
		attributes.push(json!({"id":key,"expression":expr}));
	}
	Ok(Json(
		json!({"source":"config.standardAttributes","editable":editable,"resourceVersion":revision(source),
 "value":{"hierarchy":hierarchy,"attributes":attributes}}),
	))
}

pub(super) async fn read(
	State(app): State<App>,
	Extension(auth): Extension<AuthorizationContext>,
) -> Result<Json<Value>, ErrorResponse> {
	let source = app.cfg()?.read_to_string().await?;
	let config: Value = yaml::from_str(&source)?;
	project(&source, &config, editable(&app, &config, &auth))
}

pub(super) async fn save(
	State(app): State<App>,
	Extension(auth): Extension<AuthorizationContext>,
	headers: HeaderMap,
	uri: axum::http::Uri,
	Json(body): Json<Definition>,
) -> Result<Json<Value>, ErrorResponse> {
	let preview = match uri.query() {
		None | Some("waitForReload=true") => false,
		Some("dryRun=All") => true,
		_ => return Err(invalid("Unsupported save option")),
	};
	if headers.get_all("if-match").iter().count() != 1 || headers.contains_key("if-none-match") {
		return Err(ErrorResponse::Status(
			StatusCode::PRECONDITION_REQUIRED,
			"Expected a configuration version".into(),
		));
	}
	let _writer = app.state.config_reload_status.file_write.lock().await;
	let source = app.cfg()?.read_to_string().await?;
	let mut config: Value = yaml::from_str(&source)?;
	if !editable(&app, &config, &auth) {
		return Err(access::denied());
	}
	if headers["if-match"] != revision(&source) {
		return Err(ErrorResponse::Status(
			StatusCode::PRECONDITION_FAILED,
			"Reload dimensions before saving".into(),
		));
	}
	let mut values = serde_json::Map::new();
	if !body
		.hierarchy
		.iter()
		.map(|d| d.id.as_str())
		.eq(SCOPES.map(|(id, _)| id))
	{
		return Err(invalid("Standalone scopes must be group and user"));
	}
	for (field, (_, default)) in body.hierarchy.into_iter().zip(SCOPES) {
		if field.expression != default {
			values.insert(field.id, field.expression.into());
		}
	}
	for field in body.attributes {
		if !crate::rbac::valid(&field.id)
			|| matches!(field.id.as_str(), "model" | "provider" | "group" | "user")
			|| values.insert(field.id, field.expression.into()).is_some()
		{
			return Err(invalid("Invalid or duplicate standard attribute"));
		}
	}
	if config
		.get("config")
		.is_some_and(|v| !v.is_null() && !v.is_object())
		|| !config.is_object()
	{
		return Err(invalid("Invalid gateway configuration"));
	}
	config["config"]["standardAttributes"] = Value::Object(values);
	let content = render_file_config(&source, &config)?;
	let path = config_file_path(&app)?;
	validate_file_change(&app, &path, &content)
		.await
		.map_err(|_| invalid("Invalid expression or referenced attribute"))?;
	if app.state.storage.mode == ConfigStoreMode::Hybrid {
		let rows = app
			.config_resource_store()?
			.list(None)
			.await
			.map_err(resource_api_error)?;
		let merged = crate::config_store::materialize_runtime_config(&content, rows)
			.map_err(resource_api_error)?;
		validate_config_in_task(&app, merged)
			.await
			.map_err(|_| invalid("Invalid expression or referenced attribute"))?;
	}
	if !preview {
		if app.cfg()?.read_to_string().await? != source {
			return Err(ErrorResponse::Status(
				StatusCode::PRECONDITION_FAILED,
				"Configuration changed".into(),
			));
		}
		commit_file(&app, &path, &content).await?;
	}
	project(if preview { &source } else { &content }, &config, true)
}

#[cfg(test)]
mod tests {
	use super::*;
	#[tokio::test]
	async fn edits_are_validated_and_versioned() {
		let dir = tempfile::tempdir().unwrap();
		let path = dir.path().join("config.yaml");
		let source = "# keep this\nconfig:\n  standardAttributes:\n    costCenter: jwt.team\n";
		fs_err::write(&path, source).unwrap();
		let mut app = super::super::tests::test_app(false);
		Arc::get_mut(&mut app.state).unwrap().xds.local_config = Some(ConfigSource::File(path.clone()));
		let get = async || {
			read(
				State(app.clone()),
				Extension(AuthorizationContext::default()),
			)
			.await
			.unwrap()
			.0
		};
		let initial = get().await;
		assert_eq!(initial["editable"], true);
		let mut value = initial["value"].clone();
		assert_eq!(value["attributes"][0]["id"], "costCenter");
		let put = async |data: Value, uri: &str| {
			let mut headers = HeaderMap::new();
			headers.insert("if-match", revision(source).parse().unwrap());
			save(
				State(app.clone()),
				Extension(AuthorizationContext::default()),
				headers,
				uri.parse().unwrap(),
				Json(serde_json::from_value(data).unwrap()),
			)
			.await
		};
		let mut bad = value.clone();
		bad["attributes"][0]["expression"] = "jwt.".into();
		assert!(put(bad, "/").await.is_err());
		value["attributes"][0]["expression"] = "jwt.costCenter".into();
		let _ = put(value.clone(), "/?dryRun=All").await.unwrap();
		assert_eq!(fs_err::read_to_string(&path).unwrap(), source);
		let saved = put(value.clone(), "/").await.unwrap().0;
		assert_eq!(saved, get().await);
		assert_eq!(saved["value"], value);
		let text = fs_err::read_to_string(&path).unwrap();
		assert!(
			text.contains("# keep this")
				&& text.contains("jwt.costCenter")
				&& !text.contains("coalesce(")
		);
		assert!(matches!(
			put(value, "/").await,
			Err(ErrorResponse::Status(StatusCode::PRECONDITION_FAILED, _))
		));
	}
}
