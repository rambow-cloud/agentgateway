use std::future::Future;
use std::sync::Arc;
use std::time::Duration;

use agent_core::version::BuildInfo;
use axum::extract::{Path, Query, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::sse::Event;
use axum::response::{IntoResponse, Redirect, Response, Sse};
use axum::routing::{get, post, put};
use axum::{Extension, Json, Router};
use chrono::Utc;
use include_dir::Dir;
use serde::{Serialize, Serializer};
use serde_json::Value;
use tokio::sync::mpsc;
use tokio_stream::wrappers::ReceiverStream;
use tower::ServiceExt;
use tower_serve_static::ServeDir;
use tracing::debug;

use crate::cel::{self, ExecutorSerde};
use crate::config_store::{
	ConfigResource, ConfigResourceError, ConfigResourceKind, ConfigResourceStore,
	ConfigResourceUpsertRequest, ConfigResourcesResponse, PreparedResource,
};
use crate::llm::catalog::ModelCatalog;
use crate::types::local::RuntimeConfigInfo;
use crate::{Config, ConfigSource, ConfigStoreMode, yaml};

mod access;
mod accounting;
pub(crate) mod archive;
mod audit;
pub(crate) mod client_setup;
mod destinations;
mod dimensions;
pub(crate) mod management;
mod model_hints;
mod releases;
#[derive(Clone, Copy)]
pub(crate) struct AdminListener;

const BASE_COSTS_FILE: &str = "base-costs.json";
const CONFIG_SCHEMA_HEADER: &str =
	"# yaml-language-server: $schema=https://agentgateway.dev/schema/config\n";

#[derive(Clone, Debug)]
struct App {
	state: Arc<Config>,
	config_resource_store: Option<ConfigResourceStore>,
	resource_manager: crate::resource_manager::ResourceManager,
	model_catalog: Arc<ModelCatalog>,
}

impl App {
	pub fn cfg(&self) -> Result<ConfigSource, ErrorResponse> {
		self
			.state
			.xds
			.local_config
			.clone()
			.ok_or(ErrorResponse::String("local config not setup".to_string()))
	}

	fn ensure_writable(&self) -> Result<(), ErrorResponse> {
		if self.state.storage.is_read_only() {
			return Err(ErrorResponse::Status(
				StatusCode::FORBIDDEN,
				"UI is configured as read-only".to_string(),
			));
		}
		Ok(())
	}

	fn budget_writes(&self) -> bool {
		self.state.database.is_some() && self.resource_writes()
	}
	fn resource_writes(&self) -> bool {
		!self.state.storage.is_read_only()
			&& self.state.fleet.is_none()
			&& match self.state.storage.mode {
				ConfigStoreMode::File => {
					self.ensure_file_writable().is_ok() && config_file_path(self).is_ok()
				},
				ConfigStoreMode::Hybrid => self.config_resource_store.is_some(),
				ConfigStoreMode::ReadOnly => false,
			}
	}
	fn ensure_file_writable(&self) -> Result<(), ErrorResponse> {
		self.ensure_writable()?;
		if self.state.storage.file_read_only {
			return Err(ErrorResponse::Status(
				StatusCode::FORBIDDEN,
				"Configuration files are managed externally".to_string(),
			));
		}
		Ok(())
	}

	fn config_resource_store(&self) -> Result<ConfigResourceStore, ErrorResponse> {
		if self.state.storage.mode != ConfigStoreMode::Hybrid {
			return Err(ErrorResponse::Status(
				StatusCode::FORBIDDEN,
				"config resource APIs require config.storage.mode=hybrid".to_string(),
			));
		}
		self
			.config_resource_store
			.clone()
			.ok_or_else(|| ErrorResponse::String("config resource store was not initialized".to_string()))
	}
}

pub(crate) static EMPTY_ASSETS_DIR: Dir<'static> = Dir::new("", &[]);

pub fn router(
	cfg: Arc<Config>,
	model_catalog: Arc<ModelCatalog>,
	config_resource_store: Option<ConfigResourceStore>,
	resource_manager: crate::resource_manager::ResourceManager,
	assets_dir: &'static Dir<'static>,
) -> Router {
	let app = App {
		state: cfg.clone(),
		config_resource_store,
		resource_manager,
		model_catalog,
	};
	let router = Router::new()
		.route(
			"/api/config/fleet",
			get(releases::list).post(releases::change),
		)
		.route(
			"/api/scim/{organization}/v2/{kind}",
			get(access::scim::serve).post(access::scim::serve),
		)
		.route(
			"/api/scim/{organization}/v2/{kind}/{id}",
			get(access::scim::serve)
				.put(access::scim::serve)
				.patch(access::scim::serve)
				.delete(access::scim::serve),
		)
		.route("/api/config/access/directory", get(access::directory))
		.route("/api/config/access/activity", get(access::activity))
		.route("/api/config/access", get(access::list).put(access::update))
		.route("/api/config", get(get_config).post(write_config))
		.route(
			"/api/config/dimensions",
			get(dimensions::read).put(dimensions::save),
		)
		.route(
			"/api/config/raw",
			get(get_raw_config).post(write_raw_config),
		)
		.route("/api/config/resources", get(list_config_resources))
		.route(
			"/api/config/resources/{kind}",
			get(list_config_resources_by_kind).put(upsert_config_resources_by_kind),
		)
		.route(
			"/api/config/resources/{kind}/{id}",
			put(update_config_resource).delete(delete_config_resource),
		)
		.route_layer(axum::middleware::from_fn(wait_for_reload))
		// OIDC intercepts this path to start login; without OIDC, return to the UI.
		.route(
			"/api/auth/login",
			get(|base_path: Option<Extension<UiBasePath>>| async move {
				Redirect::to(&format!("{}/ui", ui_base_path(base_path.as_deref())))
			}),
		)
		.route("/api/runtime", get(get_runtime))
		.route(
			"/api/accounting",
			get(accounting::read).post(accounting::change),
		)
		.route("/api/accounting/export", get(accounting::export))
		.route("/api/audit", get(audit::search))
		.route(
			"/api/audit/archive",
			get(archive::status).post(archive::manage),
		)
		.route("/api/audit/export", get(audit::search))
		// Legacy path
		.route("/cel", axum::routing::post(handle_cel))
		.route("/api/cel", axum::routing::post(handle_cel))
		.route("/api/logs/search", post(search_logs))
		.route("/api/logs/get", post(get_log))
		.route("/api/logs/tail", post(tail_logs))
		.route("/api/logs/analytics/summary", post(analytics_summary))
		.route("/api/costs/models", get(cost_models))
		.route("/api/costs/catalog", get(cost_catalog))
		.route("/api/costs/refresh-base", post(refresh_base_costs))
		.route("/api/config/budget-window", get(preview_budget_window))
		.route("/api/budgets/status", get(budget_status))
		.route("/api/budgets/reset", post(reset_budget))
		.route_layer(axum::middleware::from_fn_with_state(
			app.clone(),
			authorize_route,
		))
		.route_layer(axum::middleware::from_fn_with_state(
			app.clone(),
			audit::middleware,
		))
		.route_layer(axum::middleware::map_response(access::scim::errors));
	// The gateway serves login and bundled assets on its public ui:login route.
	// Static files carry no application data or validated identity. Keep all
	// management API handlers above the authorization layer.
	let router = if assets_dir.entries().is_empty() {
		router.route("/", get(crate::management::admin::handle_dashboard))
	} else {
		// Split once so each index request only inserts its <base>.
		let index = assets_dir.get_file("index.html").map(|index| {
			let html = String::from_utf8_lossy(index.contents());
			let (head, rest) = html
				.split_once("<head>")
				.expect("UI index.html must contain <head>");
			Arc::new((format!("{head}<head>"), rest.to_string()))
		});
		let ui_service = tower::service_fn(move |req| serve_ui_asset(req, assets_dir, index.clone()));
		router.nest_service("/ui", ui_service).route(
			"/",
			get(|base_path: Option<Extension<UiBasePath>>| async move {
				Redirect::permanent(&format!("{}/ui/", ui_base_path(base_path.as_deref())))
			}),
		)
	};
	router.with_state(app)
}

#[derive(serde::Deserialize)]
#[serde(rename_all = "camelCase")]
struct ConfigWriteOptions {
	#[serde(default)]
	wait_for_reload: bool,
}

tokio::task_local! {
	// Scoped to one opted-in request. Unchanged writes leave the receiver empty.
	static RELOAD_WAITER: std::cell::Cell<Option<tokio::sync::oneshot::Receiver<Result<(), String>>>>;
}

struct PendingWrite<'a>(Option<tokio::sync::MutexGuard<'a, crate::ReloadWaiters>>);

impl PendingWrite<'_> {
	// Prevent the watcher from draining waiters between persistence and registration.
	async fn begin(app: &App) -> PendingWrite<'_> {
		PendingWrite(if RELOAD_WAITER.try_with(|_| ()).is_ok() {
			Some(app.state.config_reload_status.waiters.lock().await)
		} else {
			None
		})
	}

	fn committed(self) {
		audit::persistence("committed");
		if let Some(mut waiters) = self.0 {
			let (tx, rx) = tokio::sync::oneshot::channel();
			waiters.retain(|w| !w.is_closed());
			waiters.push(tx);
			RELOAD_WAITER.with(|slot| slot.set(Some(rx)));
		}
	}
}

/// Config writes return after persistence unless the caller opts into ?waitForReload=true.
async fn wait_for_reload(
	request: axum::extract::Request,
	next: axum::middleware::Next,
) -> Result<Response, ErrorResponse> {
	use axum::http::Method;
	if !matches!(
		*request.method(),
		Method::POST | Method::PUT | Method::PATCH | Method::DELETE
	) || request.uri().query().is_none()
	{
		return Ok(next.run(request).await);
	}
	let Query(options) = Query::<ConfigWriteOptions>::try_from_uri(request.uri())
		.map_err(|e| ErrorResponse::Status(StatusCode::BAD_REQUEST, e.to_string()))?;
	if !options.wait_for_reload {
		return Ok(next.run(request).await);
	}
	let restricted = request
		.extensions()
		.get::<access::Principal>()
		.is_some_and(|p| !p.platform_admin);
	let (response, waiter) = RELOAD_WAITER
		.scope(std::cell::Cell::new(None), async {
			let response = next.run(request).await;
			(response, RELOAD_WAITER.with(std::cell::Cell::take))
		})
		.await;
	let Some(rx) = waiter.filter(|_| response.status().is_success()) else {
		return Ok(response);
	};
	let outcome = async {
		rx.await
			.unwrap_or_else(|_| Err("reload interrupted".into()))
	};
	let (status, error) = match tokio::time::timeout(Duration::from_secs(30), outcome).await {
		Ok(Ok(())) => {
			audit::persistence("applied");
			return Ok(response);
		},
		Ok(Err(error)) => (
			StatusCode::INTERNAL_SERVER_ERROR,
			if restricted {
				"Configuration saved, but reload failed".into()
			} else {
				format!("Configuration saved, but reload failed: {error}")
			},
		),
		Err(_) => (
			StatusCode::GATEWAY_TIMEOUT,
			"Configuration saved, but timed out waiting for reload".into(),
		),
	};
	audit::persistence(if status == StatusCode::GATEWAY_TIMEOUT {
		"reloadTimeout"
	} else {
		"reloadFailed"
	});
	// The original JSON may contain a generated API key that can only be returned once.
	let body = axum::body::to_bytes(response.into_body(), usize::MAX)
		.await
		.map_err(anyhow::Error::from)?;
	let saved: Value = serde_json::from_slice(&body).map_err(anyhow::Error::from)?;
	Ok(
		(
			status,
			[("cache-control", "no-store")],
			Json(serde_json::json!({"error": error, "response": saved})),
		)
			.into_response(),
	)
}

#[derive(Clone, Default)]
struct AuthorizationContext {
	legacy_directory: bool,
	permissions: Option<management::Permissions>,
	user: Option<String>,
}

impl AuthorizationContext {
	// Apply the owner predicate before pagination and aggregation. Never trust a
	// caller-supplied filter to narrow a self-service query.
	fn limit_logs(
		&self,
		resource: &str,
		filters: &mut crate::telemetry::log_store::LogFilters,
	) -> Result<(), ErrorResponse> {
		if let Some(p) = &self.permissions
			&& !p.allows(resource, management::Access::View, None, None)
		{
			let user = p.user.as_deref().ok_or_else(access::denied)?;
			if !p.allows(resource, management::Access::View, None, Some(user)) {
				return Err(access::denied());
			}
			filters.attributes.remove("agentgateway.user");
			filters.owner = Some(user.to_owned());
		}
		Ok(())
	}

	fn allows(
		&self,
		kind: ConfigResourceKind,
		id: &str,
		value: &Value,
		access: management::Access,
	) -> bool {
		self.permissions.as_ref().is_none_or(|p| {
			use ConfigResourceKind::*;
			// Scope names are configuration names, not necessarily storage IDs.
			let name = match kind {
				LlmApiKey | IdentityApiKey => value.pointer("/metadata/name").and_then(Value::as_str),
				LlmPolicy | UiPolicy | TrafficGateway => Some(id),
				McpPolicy => Some(crate::config_store::split_mcp_endpoint_id(id).1),
				_ => value.get("name").and_then(Value::as_str),
			}
			.filter(|name| !name.is_empty());
			let owner = if kind == LlmBudget {
				p.budget_owner(value)
			} else {
				value
					.pointer("/metadata/agentgateway.dev~1owner")
					.and_then(Value::as_str)
			};
			p.allows(kind.as_str(), access, name, owner)
		})
	}
	fn require_manage(
		&self,
		kind: ConfigResourceKind,
		id: &str,
		value: &Value,
	) -> Result<(), ErrorResponse> {
		if self.allows(kind, id, value, management::Access::Manage) {
			Ok(())
		} else {
			Err(access::denied())
		}
	}

	/// Prepares ownership metadata before a management resource write is persisted.
	fn authorize_write(
		&self,
		prepared: &mut PreparedResource,
		old_id: &str,
		old: Option<&Value>,
	) -> Result<(), ErrorResponse> {
		if let Some(old) = old {
			self.require_manage(prepared.kind, old_id, old)?;
		}
		if crate::config_store::is_api_key_kind(prepared.kind) {
			// Legacy directory grants identify the member. Standalone policy
			// ownership follows the creator and is immutable across updates.
			let member = prepared
				.value
				.pointer("/scope/user")
				.and_then(Value::as_str);
			let creator = match old {
				Some(old) => old
					.pointer("/metadata/agentgateway.dev~1owner")
					.and_then(Value::as_str)
					.filter(|s| !s.is_empty()),
				None => self.user.as_deref(),
			};
			if let Some(p) = &self.permissions
				&& member.is_some()
				&& member != self.user.as_deref()
				&& !p.allows(
					prepared.kind.as_str(),
					management::Access::Manage,
					None,
					None,
				) {
				return Err(access::denied());
			}
			let owner = if self.legacy_directory {
				member.or(creator)
			} else {
				creator
			};
			if let Some(owner) = owner.map(str::to_owned) {
				if !prepared.value["metadata"].is_object() {
					prepared.value["metadata"] = serde_json::json!({});
				}
				prepared.value["metadata"]["agentgateway.dev/owner"] = owner.into();
			}
		}
		self.require_manage(prepared.kind, &prepared.id, &prepared.value)
	}
}

/// Attaches the management caller context using the live `standardAttributes.user`
/// CEL mapping and the request's authentication context.
async fn authorize_route(
	State(app): State<App>,
	request: axum::extract::Request,
	next: axum::middleware::Next,
) -> Result<Response, ErrorResponse> {
	let mut request = request.map(crate::http::Body::new);
	if let Some(rbac) = &app.state.rbac {
		let principal = access::authenticate(rbac, &request)?;
		// File-granted audit permissions and existing sessions must also honor
		// suspensions, including before a serving replica has reloaded.
		// Directory reads check suspension in the same SQL snapshot as the page.
		if principal.subject.is_some() && request.uri().path() != "/api/config/access/directory" {
			let snapshot = app
				.config_resource_store()?
				.snapshot(Some(ConfigResourceKind::AccessDirectory))
				.await
				.map_err(resource_api_error)?;
			let directory = crate::rbac::Directory::read(&snapshot.resources)?;
			principal.check_session(&directory)?;
			if request.uri().path() == "/api/audit" && principal.audit {
				let names = audit::ActorNames::visible(
					directory,
					principal.subject.as_deref(),
					principal.platform_admin,
					&rbac.issuer,
				);
				request.extensions_mut().insert(Arc::new(names));
			}
		}
		request.extensions_mut().insert(principal);
	}
	// In a fleet, shared production configuration can only be published
	// through a release. Access administration remains a separate API.
	if app.state.fleet.is_some()
		&& !request.method().is_safe()
		&& (request.uri().path().starts_with("/api/config")
			|| request.uri().path() == "/api/costs/refresh-base")
		&& !matches!(
			request.uri().path(),
			"/api/config/fleet" | "/api/config/access"
		) {
		return Err(ErrorResponse::Status(
			StatusCode::FORBIDDEN,
			"Submit a fleet proposal for production configuration".into(),
		));
	}
	let attributes = app.state.logging.standard_attributes.load();
	let executor = cel::Executor::new_request(&request);
	let user = attributes
		.add
		.iter()
		.find(|(name, _)| name.as_ref() == "agentgateway.user")
		.and_then(|(_, expression)| executor.eval(expression).ok())
		.and_then(|value| match value {
			cel::Value::String(value) if !value.is_empty() => Some(value.to_string()),
			_ => None,
		});
	let admin = request.extensions().get::<AdminListener>().is_some();
	let rules = if !admin && app.state.rbac.is_none() {
		let reload = app.state.config_reload_status.state.read().unwrap();
		if reload.config.is_none() && app.state.xds.local_config.is_some() {
			return Err(ErrorResponse::Status(
				StatusCode::SERVICE_UNAVAILABLE,
				"Waiting for local configuration".into(),
			));
		}
		reload.config.as_ref().and_then(|c| c.management.clone())
	} else {
		None
	};
	let permissions = rules.map(|r| r.resolve(&executor));
	let user = if let Some(p) = &permissions {
		if !p.permits_route(request.uri().path(), request.method().is_safe()) {
			return Err(access::denied());
		}
		p.user.clone()
	} else if admin {
		// The private listener has no signed-in creator, even with custom log attributes.
		None
	} else {
		user
	};
	let (mut parts, body) = request.into_parts();
	parts.extensions.insert(AuthorizationContext {
		user,
		permissions,
		legacy_directory: app.state.rbac.is_some(),
	});
	Ok(
		next
			.run(axum::extract::Request::from_parts(
				parts,
				axum::body::Body::new(body),
			))
			.await,
	)
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct RuntimeInfo {
	user: Option<RuntimeUser>,
	build: RuntimeBuildInfo,
	ui: RuntimeUiInfo,
	#[serde(skip_serializing_if = "Option::is_none")]
	model_hints: Option<&'static model_hints::ModelHints>,
	/// Summary of the last successfully loaded local config.
	#[serde(skip_serializing_if = "Option::is_none")]
	config: Option<RuntimeConfigInfo>,
	config_reload: RuntimeConfigReloadInfo,
}

/// Standalone config reload outcome, mirroring the `config_synchronized` metric.
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct RuntimeConfigReloadInfo {
	#[serde(skip_serializing_if = "Option::is_none")]
	applied_database_generation: Option<i64>,
	synchronized: bool,
	last_error: Option<String>,
}

/// Display-only identity from standardAttributes.user, with optional JWT profile details.
#[derive(Clone, Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct RuntimeUser {
	pub subject: Option<String>,
	pub name: Option<String>,
	pub email: Option<String>,
	pub can_logout: bool,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct RuntimeBuildInfo {
	version: &'static str,
	git_revision: &'static str,
	rust_version: &'static str,
	build_profile: &'static str,
	build_target: &'static str,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct RuntimeUiInfo {
	features: RuntimeFeatures,
	audit_archive: bool,
	metering: bool,
	#[serde(skip_serializing_if = "Option::is_none")]
	fleet: Option<crate::fleet::Fleet>,
	gateway_mode: GatewayRuntimeMode,
	config_store_mode: ConfigStoreMode,
	#[serde(skip_serializing_if = "Option::is_none")]
	access: Option<access::Principal>,
	config_read_only: bool,
	file_read_only: bool,
	#[serde(skip_serializing_if = "Option::is_none")]
	client_setup: Option<client_setup::ClientSetup>,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct RuntimeKeyAccess {
	user: Option<String>,
	view_global: bool,
	view_llm: bool,
	create_global: bool,
	create_llm: bool,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct RuntimeLogAccess {
	logs: bool,
	analytics: bool,
	settings: bool,
	own_logs: bool,
	own_analytics: bool,
}
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct RuntimeFeatures {
	#[serde(skip_serializing_if = "Option::is_none")]
	log_access: Option<RuntimeLogAccess>,
	#[serde(skip_serializing_if = "Option::is_none")]
	key_access: Option<RuntimeKeyAccess>,
	budget_database: bool,
	cost_management_writes: bool,
	dimensions: bool,
	telemetry: bool,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
enum GatewayRuntimeMode {
	Standalone,
	Xds,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
enum ConfigResourceSource {
	File,
	Database,
}

/// A configuration resource.
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct UiConfigResource {
	#[serde(skip_serializing_if = "Option::is_none")]
	resource_kind: Option<&'static str>,
	#[serde(skip_serializing_if = "Option::is_none")]
	editable: Option<bool>,
	/// The resource kind.
	kind: ConfigResourceKind,
	/// The resource id, unique within its kind.
	id: String,
	/// The stable UUID for a stored resource. Preserved across updates and renames.
	#[serde(skip_serializing_if = "Option::is_none")]
	uid: Option<String>,
	/// The resource, in the configuration file format of its kind. The value is an object for
	/// non-policy kinds. For policy kinds, it has the policy's configuration shape, which can be an
	/// array or null for some IDs.
	value: ResourceValue,
	#[serde(skip_serializing_if = "Option::is_none")]
	budget_status: Option<crate::http::budget::BudgetStatus>,
	#[serde(skip_serializing_if = "Vec::is_empty")]
	budget_scopes: Vec<crate::http::budget::BudgetStatus>,
	#[serde(skip_serializing_if = "Option::is_none")]
	reset_version: Option<String>,
	#[serde(skip_serializing_if = "Option::is_none")]
	resource_version: Option<String>,
	source: ConfigResourceSource,
	/// The stored revision, incremented on each change. Present only for stored resources.
	#[serde(skip_serializing_if = "Option::is_none")]
	revision: Option<i64>,
	/// When the resource was first stored. Present only for stored resources.
	#[serde(skip_serializing_if = "Option::is_none")]
	created_at: Option<chrono::DateTime<Utc>>,
	/// When the resource was last changed. Present only for stored resources.
	#[serde(skip_serializing_if = "Option::is_none")]
	updated_at: Option<chrono::DateTime<Utc>>,
	/// What the write did. Present only on resources returned by a `PUT` in `hybrid` mode;
	/// `file`-mode `PUT` responses and lists omit it. Rewriting a stored resource with an
	/// unchanged value reports `unchanged` and does not increment its `revision`.
	#[serde(skip_serializing_if = "Option::is_none")]
	result: Option<crate::config_store::WriteResult>,
}

// Keep file-owned nanodollar amounts as numeric JSON literals on the wire.
#[derive(Serialize)]
#[serde(untagged)]
enum ResourceValue {
	Json(Value),
	PreciseBudget {
		#[serde(flatten)]
		fields: serde_json::Map<String, Value>,
		limit: ExactLimit,
	},
}
#[derive(Serialize)]
struct ExactLimit {
	unit: Value,
	amount: Box<serde_json::value::RawValue>,
}

/// A list of configuration resources.
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct UiConfigResourcesResponse {
	/// The resources.
	resources: Vec<UiConfigResource>,
}

impl From<ConfigResource> for UiConfigResource {
	fn from(resource: ConfigResource) -> Self {
		Self {
			resource_kind: None,
			editable: None,
			kind: resource.kind,
			id: resource.id,
			uid: resource.uid,
			value: ResourceValue::Json(resource.value),
			budget_status: None,
			budget_scopes: vec![],
			reset_version: None,
			resource_version: None,
			source: ConfigResourceSource::Database,
			revision: Some(resource.revision),
			created_at: Some(resource.created_at),
			updated_at: Some(resource.updated_at),
			result: resource.result,
		}
	}
}

impl From<PreparedResource> for UiConfigResource {
	fn from(resource: PreparedResource) -> Self {
		Self {
			resource_kind: None,
			editable: None,
			kind: resource.kind,
			id: resource.id,
			uid: None,
			value: ResourceValue::Json(resource.value),
			budget_status: None,
			budget_scopes: vec![],
			reset_version: None,
			resource_version: None,
			source: ConfigResourceSource::File,
			revision: None,
			created_at: None,
			updated_at: None,
			result: None,
		}
	}
}

impl From<ConfigResourcesResponse> for UiConfigResourcesResponse {
	fn from(response: ConfigResourcesResponse) -> Self {
		Self {
			resources: response
				.resources
				.into_iter()
				.map(UiConfigResource::from)
				.collect(),
		}
	}
}

async fn get_runtime(State(app): State<App>, req: axum::extract::Request) -> impl IntoResponse {
	let req = req.map(crate::http::Body::new);
	// Use the same compiled, reloadable mapping as request logs, even when log
	// storage is disabled. This is display metadata, not an authentication check.
	let attributes = app.state.logging.standard_attributes.load();
	let executor = cel::Executor::new_request(&req);
	let session = req
		.extensions()
		.get::<crate::http::oidc::AuthenticatedSession>();
	let claims = req.extensions().get::<crate::http::jwt::Claims>();
	let subject = attributes
		.add
		.iter()
		.find(|(name, _)| name.as_ref() == "agentgateway.user")
		.and_then(|(_, expression)| executor.eval(expression).ok())
		.and_then(|value| match value {
			cel::Value::String(value) => Some(value.trim().to_owned()),
			_ => None,
		})
		.filter(|value| !value.is_empty())
		.or_else(|| {
			// A custom display mapping must not hide the account menu and logout
			// for an authenticated OIDC session. Other identities retain that mapping.
			session?;
			claims?
				.inner
				.get("sub")?
				.as_str()
				.map(str::trim)
				.filter(|value| !value.is_empty())
				.map(str::to_owned)
		});
	let user = subject.map(|subject| {
		let [name, email, username] = ["name", "email", "preferred_username"].map(|key| {
			claims
				.and_then(|claims| claims.inner.get(key))
				.and_then(serde_json::Value::as_str)
				.map(str::trim)
				.filter(|v| !v.is_empty())
				.map(str::to_owned)
		});
		RuntimeUser {
			subject: Some(subject),
			name: name.or(username),
			email,
			can_logout: session.is_some_and(|session| session.can_logout),
		}
	});
	let access = req.extensions().get::<access::Principal>().cloned();
	let permissions = req
		.extensions()
		.get::<AuthorizationContext>()
		.and_then(|a| a.permissions.as_ref());
	let restricted = access.as_ref().is_some_and(|who| !who.platform_admin)
		|| permissions.is_some_and(|p| !p.allows("config", management::Access::View, None, None));
	let model_hints = if restricted || app.state.storage.is_read_only() {
		None
	} else {
		Some(model_hints::get().await)
	};
	let reload = app.state.config_reload_status.state.read().unwrap();
	let build = BuildInfo::new();
	(
		[("cache-control", "no-store")],
		Json(RuntimeInfo {
			user,
			build: RuntimeBuildInfo {
				version: build.version,
				git_revision: build.git_revision,
				rust_version: build.rust_version,
				build_profile: build.build_profile,
				build_target: build.build_target,
			},
			ui: RuntimeUiInfo {
				features: RuntimeFeatures {
					log_access: permissions.map(|p| RuntimeLogAccess {
						logs: p.permits_route("/api/logs/search", true),
						analytics: p.permits_route("/api/logs/analytics/summary", true),
						settings: p.permits_route("/api/config/raw", false) && app.resource_writes(),
						own_logs: !p.allows("logs", management::Access::View, None, None),
						own_analytics: !p.allows("analytics", management::Access::View, None, None),
					}),
					key_access: permissions.map(|p| {
						let writable = app.resource_writes();
						RuntimeKeyAccess {
							user: p.user.clone(),
							view_global: p.permits_route("/api/config/resources/identity.apiKey", true),
							view_llm: p.permits_route("/api/config/resources/llm.apiKey", true),
							create_global: writable && p.can_create_key("identity.apiKey"),
							create_llm: writable && p.can_create_key("llm.apiKey"),
						}
					}),
					budget_database: app.state.database.is_some(),
					cost_management_writes: app.budget_writes()
						&& access.as_ref().is_none_or(|a| a.platform_admin)
						&& permissions
							.is_none_or(|p| p.permits_route("/api/config/resources/llm.budget", false)),
					dimensions: !restricted && app.state.xds.local_config.is_some(),
					telemetry: crate::telemetry::log_store::enabled()
						&& (!restricted
							|| permissions.is_some_and(|p| {
								p.permits_route("/api/logs/search", true)
									|| p.permits_route("/api/logs/analytics/summary", true)
							})),
				},
				audit_archive: !restricted && app.state.audit_archive.is_some(),
				metering: !restricted && app.state.metering.is_some(),
				fleet: if restricted {
					None
				} else {
					app.state.fleet.clone()
				},
				gateway_mode: if app.state.xds.address.is_some() {
					GatewayRuntimeMode::Xds
				} else {
					GatewayRuntimeMode::Standalone
				},
				config_store_mode: app.state.storage.mode,
				access,
				config_read_only: app.state.storage.is_read_only(),
				file_read_only: app.state.storage.is_read_only() || app.state.storage.file_read_only,
				client_setup: reload
					.config
					.as_ref()
					.filter(|_| !restricted)
					.and_then(|config| config.client_setup.clone()),
			},
			model_hints,
			config: reload.config.clone().filter(|_| !restricted),
			config_reload: RuntimeConfigReloadInfo {
				applied_database_generation: reload.applied_database_generation.filter(|_| !restricted),
				synchronized: reload.last_error.is_none(),
				last_error: reload.last_error.clone().filter(|_| !restricted),
			},
		}),
	)
}

async fn serve_ui_asset(
	req: http::Request<axum::body::Body>,
	assets: &'static Dir<'static>,
	index: Option<Arc<(String, String)>>,
) -> Result<Response, std::convert::Infallible> {
	if should_serve_ui_index(req.uri().path()) {
		let Some(index) = index else {
			return Ok(StatusCode::NOT_FOUND.into_response());
		};
		let (head, rest) = &*index;
		// Assets are relative; <base> anchors them and tells the UI where it lives.
		let html = format!(
			"{head}<base href=\"{}/ui/\">{rest}",
			ui_base_path(req.extensions().get())
		);
		return Ok(
			(
				[(http::header::CONTENT_TYPE, "text/html; charset=utf-8")],
				html,
			)
				.into_response(),
		);
	}
	ServeDir::new(assets)
		.oneshot(req)
		.await
		.map(|response| response.map(axum::body::Body::new))
}

/// Set by the gateway route the UI is attached to, from `ui.basePath`.
#[derive(Clone)]
pub(crate) struct UiBasePath(pub agent_core::strng::Strng);

fn ui_base_path(base_path: Option<&UiBasePath>) -> &str {
	base_path.map_or("", |v| v.0.as_str())
}

pub(crate) fn validate_ui_base_path(path: &str) -> anyhow::Result<()> {
	// Goes into HTML and Location headers, so only plain path characters.
	if !path.is_empty()
		&& (!path.starts_with('/')
			|| path.ends_with('/')
			|| path.contains("//")
			|| !path
				.chars()
				.all(|c| c.is_ascii_alphanumeric() || "/-._~%".contains(c)))
	{
		anyhow::bail!(
			"must be a path such as /agentgateway, without a trailing '/', using only letters, digits, '/', '-', '.', '_', '~' and '%'; got {path:?}"
		);
	}
	Ok(())
}

fn should_serve_ui_index(path: &str) -> bool {
	let path = path.trim_start_matches('/');
	path.is_empty() || (!path.starts_with("assets/") && !path.contains('.'))
}

#[derive(Debug, thiserror::Error)]
enum ErrorResponse {
	#[error("{0}")]
	String(String),
	#[error("{1}")]
	Status(StatusCode, String),
	#[error("{0}")]
	Anyhow(#[from] anyhow::Error),
	#[error("{0}")]
	GenerationConflict(String),
}

impl Serialize for ErrorResponse {
	fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
	where
		S: Serializer,
	{
		self.to_string().serialize(serializer)
	}
}

impl IntoResponse for ErrorResponse {
	fn into_response(self) -> Response {
		let status = match &self {
			Self::Status(status, _) => *status,
			Self::GenerationConflict(_) => StatusCode::CONFLICT,
			Self::String(_) | Self::Anyhow(_) => StatusCode::INTERNAL_SERVER_ERROR,
		};
		(status, Json(self)).into_response()
	}
}

/// Parses a resource kind from an API path. `session.key` is internal and never exposed.
fn parse_api_kind(kind: &str) -> Result<ConfigResourceKind, ErrorResponse> {
	match kind.parse::<ConfigResourceKind>() {
		Ok(ConfigResourceKind::AccessDirectory | ConfigResourceKind::SessionKey) => {
			Err(resource_api_error(ConfigResourceError::InvalidRequest(
				format!("unsupported config resource kind: {kind}"),
			)))
		},
		res => res.map_err(resource_api_error),
	}
}

async fn get_config(State(app): State<App>) -> Result<Json<Value>, ErrorResponse> {
	Ok(Json(read_file_config(&app).await?))
}

async fn write_config(
	State(app): State<App>,
	Json(config_json): Json<Value>,
) -> Result<Json<Value>, ErrorResponse> {
	app.ensure_file_writable()?;
	let _writer = app.state.config_reload_status.file_write.lock().await;
	persist_file_config(&app, &config_json).await?;
	Ok(Json(
		serde_json::json!({"status": "success", "message": "Configuration written successfully"}),
	))
}

/// Returns the configuration file exactly as it is on disk, comments included.
async fn get_raw_config(State(app): State<App>) -> Result<String, ErrorResponse> {
	Ok(app.cfg()?.read_to_string().await?)
}

/// Writes the request body verbatim as the configuration file after validating it.
///
/// Requiring `application/yaml` prevents cross-origin writes without a CORS preflight.
async fn write_raw_config(
	State(app): State<App>,
	headers: HeaderMap,
	body: String,
) -> Result<Json<Value>, ErrorResponse> {
	ensure_yaml_content_type(&headers)?;
	app.ensure_file_writable()?;
	let _writer = app.state.config_reload_status.file_write.lock().await;
	let file_path = config_file_path(&app)?;
	write_validated_config(&app, &file_path, body).await?;
	Ok(Json(
		serde_json::json!({"status": "success", "message": "Configuration written successfully"}),
	))
}

async fn persist_file_config(app: &App, config_json: &Value) -> Result<(), ErrorResponse> {
	let file_path = config_file_path(app)?;
	let current = fs_err::tokio::read_to_string(&file_path)
		.await
		.map_err(anyhow::Error::from)?;
	let content = render_file_config(&current, config_json)?;
	write_validated_config(app, &file_path, content).await
}

fn render_file_config(current: &str, config_json: &Value) -> Result<String, ErrorResponse> {
	let yaml_file_content = {
		let mut document =
			yaml_serde_edit::YamlObject::<Value>::parse(current).map_err(anyhow::Error::from)?;
		// Attempt to edit it in place, or fallback to complete replacement
		let content = match document.set(config_json.clone()) {
			Ok(()) => document.get_string().to_owned(),
			Err(yaml_serde_edit::Error::RoundTrip) => yaml::to_string(config_json)?,
			Err(e) => return Err(anyhow::Error::from(e).into()),
		};
		if content
			.lines()
			.any(|line| line.trim_start().starts_with("# yaml-language-server:"))
		{
			content.to_owned()
		} else {
			format!("{CONFIG_SCHEMA_HEADER}{content}")
		}
	};
	if current.contains("budgets") {
		let precise = crate::http::budget::amounts::precise_limits(current)?;
		if !precise.is_empty()
			&& precise != crate::http::budget::amounts::precise_limits(&yaml_file_content)?
		{
			return Err(ErrorResponse::Status(
				StatusCode::UNPROCESSABLE_ENTITY,
				"Edit high precision budget limits in the YAML configuration file.".into(),
			));
		}
	}
	Ok(yaml_file_content)
}

const RAW_CONFIG_CONTENT_TYPE: &str = "application/yaml";

fn ensure_yaml_content_type(headers: &HeaderMap) -> Result<(), ErrorResponse> {
	let mime = headers
		.get(http::header::CONTENT_TYPE)
		.and_then(|value| value.to_str().ok())
		.map(|value| value.split(';').next().unwrap_or_default().trim())
		.unwrap_or_default();
	if mime.eq_ignore_ascii_case(RAW_CONFIG_CONTENT_TYPE) {
		return Ok(());
	}
	Err(ErrorResponse::Status(
		StatusCode::UNSUPPORTED_MEDIA_TYPE,
		format!("raw configuration must be sent as {RAW_CONFIG_CONTENT_TYPE}"),
	))
}

fn config_file_path(app: &App) -> Result<std::path::PathBuf, ErrorResponse> {
	match app.cfg()? {
		ConfigSource::File(path) => Ok(path),
		ConfigSource::Static(_) => Err(ErrorResponse::String(
			"Cannot write to static config".to_string(),
		)),
	}
}

/// Validates the full YAML text and writes it to the configuration file only if it loads.
async fn write_validated_config(
	app: &App,
	file_path: &std::path::Path,
	yaml_file_content: String,
) -> Result<(), ErrorResponse> {
	validate_file_change(app, file_path, &yaml_file_content).await?;
	commit_file(app, file_path, &yaml_file_content).await
}

async fn validate_file_change(
	app: &App,
	file_path: &std::path::Path,
	yaml_file_content: &str,
) -> Result<(), ErrorResponse> {
	let expanded = crate::types::local::expand_env(yaml_file_content)?;
	if app.state.storage.mode == ConfigStoreMode::Hybrid {
		let original = fs_err::tokio::read_to_string(file_path)
			.await
			.map_err(anyhow::Error::from)?;
		let expanded_original = crate::types::local::expand_env(&original)?;
		for (current, candidate) in [
			(&original, yaml_file_content),
			(&expanded_original, &expanded),
		] {
			let old: Value = yaml::from_str(current)?;
			let new: Value = yaml::from_str(candidate)?;
			if old.get("roleBindings") != new.get("roleBindings")
				|| (old.get("roleBindings").is_some()
					&& old.pointer("/config/standardAttributes") != new.pointer("/config/standardAttributes"))
			{
				return Err(ErrorResponse::Status(
					StatusCode::FORBIDDEN,
					"Manage traffic role bindings and their attributes in the gateway file".into(),
				));
			}
		}
	}
	if let Err(e) = validate_config_in_task(app, expanded).await {
		return Err(ErrorResponse::String(e.to_string()));
	}

	Ok(())
}

async fn commit_file(
	app: &App,
	file_path: &std::path::Path,
	yaml_file_content: &str,
) -> Result<(), ErrorResponse> {
	let pending = PendingWrite::begin(app).await;
	fs_err::tokio::write(file_path, yaml_file_content)
		.await
		.map_err(|e| ErrorResponse::Anyhow(e.into()))?;
	pending.committed();
	Ok(())
}

async fn list_config_resources(
	Extension(auth): Extension<AuthorizationContext>,
	State(app): State<App>,
) -> Result<Json<UiConfigResourcesResponse>, ErrorResponse> {
	list_resources(&app, &auth, None, false).await.map(Json)
}

#[derive(serde::Deserialize)]
struct ResourceQuery {
	view: Option<String>,
}

async fn list_config_resources_by_kind(
	Query(query): Query<ResourceQuery>,
	Extension(auth): Extension<AuthorizationContext>,
	State(app): State<App>,
	Path(kind): Path<String>,
) -> Result<Json<UiConfigResourcesResponse>, ErrorResponse> {
	let kind = parse_api_kind(&kind)?;
	let inventory =
		kind == ConfigResourceKind::LlmProvider && query.view.as_deref() == Some("destinations");
	list_resources(&app, &auth, Some(kind), inventory)
		.await
		.map(Json)
}

async fn list_resources(
	app: &App,
	auth: &AuthorizationContext,
	kind: Option<ConfigResourceKind>,
	inventory: bool,
) -> Result<UiConfigResourcesResponse, ErrorResponse> {
	let mut resources = Vec::new();
	let mut precise = std::collections::HashMap::new();
	if app.state.xds.local_config.is_some() {
		let source = app.cfg()?.read_to_string().await?;
		let config: Value = yaml::from_str(&source)?;
		if inventory {
			destinations::append_backends(&mut resources, &config, auth);
		}
		if kind.is_none_or(|k| k == ConfigResourceKind::LlmBudget)
			&& config.pointer("/llm/budgets").is_some()
		{
			precise = crate::http::budget::amounts::precise_limits(&source)?;
		}
		resources.extend(
			crate::config_store::file_config_resources(&config, kind)
				.into_iter()
				.map(UiConfigResource::from),
		);
	}
	if app.state.storage.mode == ConfigStoreMode::Hybrid {
		let store = app.config_resource_store()?;
		let rows = if app.state.rbac.is_some() && kind == Some(ConfigResourceKind::LlmPolicy) {
			store
				.snapshot_with_directory(ConfigResourceKind::LlmPolicy)
				.await
				.map_err(resource_api_error)?
				.resources
		} else {
			store.list(kind).await.map_err(resource_api_error)?
		};
		if app.state.rbac.is_some() && kind.is_none_or(|k| k == ConfigResourceKind::LlmPolicy) {
			resources.push(
				PreparedResource {
					kind: ConfigResourceKind::LlmPolicy,
					id: "tenancy".into(),
					value: crate::rbac::Directory::read(&rows)?.tenancy(),
				}
				.into(),
			);
		}
		resources.extend(
			rows
				.into_iter()
				.filter(|r| r.kind != ConfigResourceKind::AccessDirectory)
				.map(UiConfigResource::from),
		);
	}
	resources.retain(|r| matches!(&r.value, ResourceValue::Json(v) if auth.allows(r.kind, &r.id, v, management::Access::View)));
	for row in &mut resources {
		if auth.permissions.is_some()
			&& (crate::config_store::is_api_key_kind(row.kind)
				|| matches!(
					row.kind,
					ConfigResourceKind::LlmProvider
						| ConfigResourceKind::LlmModel
						| ConfigResourceKind::TrafficGateway
						| ConfigResourceKind::TrafficRoute
						| ConfigResourceKind::TrafficTcpRoute
				))
			&& let ResourceValue::Json(value) = &row.value
		{
			row.editable = Some(
				app.resource_writes()
					&& (app.state.storage.mode == ConfigStoreMode::File
						|| matches!(row.source, ConfigResourceSource::Database))
					&& auth.allows(row.kind, &row.id, value, management::Access::Manage),
			);
		}
		if inventory && row.resource_kind.is_none() {
			row.resource_kind = Some("Provider");
			row.value = ResourceValue::Json(serde_json::json!({"type":"ai","name":row.id}));
		}
		if row.kind == ConfigResourceKind::LlmBudget
			&& let ResourceValue::Json(value) = &row.value
		{
			if app.budget_writes() && auth.allows(row.kind, &row.id, value, management::Access::Manage) {
				row.reset_version = Some(match row.source {
					ConfigResourceSource::File => file_budget_tag(value, precise.get(&row.id))?,
					ConfigResourceSource::Database => stored_budget_tag(row.uid.as_deref(), row.revision),
				});
				if app.state.storage.mode == ConfigStoreMode::File
					|| matches!(row.source, ConfigResourceSource::Database)
				{
					row.resource_version.clone_from(&row.reset_version);
				}
			}
			let exact = precise.get(&row.id).map(String::as_str);
			let policy = &app.state.budget_policy;
			if value["subject"]
				.as_object()
				.is_some_and(|s| s.values().any(|v| v == "*"))
			{
				row.budget_scopes = policy.wildcard_status(value, exact);
			} else {
				row.budget_status = policy.attribute_status(value, exact);
			}
		}
		if row.kind == ConfigResourceKind::LlmBudget
			&& matches!(row.source, ConfigResourceSource::File)
			&& let Some(text) = precise.remove(&row.id)
			&& let ResourceValue::Json(Value::Object(fields)) = &mut row.value
		{
			let mut limit = fields.remove("limit").unwrap_or_default();
			row.value = ResourceValue::PreciseBudget {
				fields: std::mem::take(fields),
				limit: ExactLimit {
					unit: limit["unit"].take(),
					amount: serde_json::value::RawValue::from_string(text).map_err(anyhow::Error::from)?,
				},
			};
		}
	}
	Ok(UiConfigResourcesResponse { resources })
}

async fn read_file_config(app: &App) -> Result<Value, ErrorResponse> {
	let config = app.cfg()?.read_to_string().await?;
	yaml::from_str(&config).map_err(ErrorResponse::Anyhow)
}

fn resource_body<T: serde::de::DeserializeOwned>(
	kind: ConfigResourceKind,
	body: &serde_json::value::RawValue,
	batch: bool,
) -> Result<T, ErrorResponse> {
	let parsed = serde_json::from_str(body.get())
		.map_err(|e| ErrorResponse::Status(StatusCode::UNPROCESSABLE_ENTITY, e.to_string()))?;
	if kind == ConfigResourceKind::LlmBudget {
		crate::http::budget::amounts::validate_request(body.get(), batch)
			.map_err(|e| ErrorResponse::Status(StatusCode::UNPROCESSABLE_ENTITY, e.to_string()))?;
	}
	Ok(parsed)
}

async fn upsert_config_resources_by_kind(
	State(app): State<App>,
	Extension(auth): Extension<AuthorizationContext>,
	Path(kind): Path<String>,
	headers: HeaderMap,
	Json(body): Json<Box<serde_json::value::RawValue>>,
) -> Result<Json<UiConfigResourcesResponse>, ErrorResponse> {
	app.ensure_writable()?;
	let kind = parse_api_kind(&kind)?;
	let mut request: ConfigResourceUpsertRequest = resource_body(kind, &body, true)?;
	let create_only = parse_if_none_match(&headers)?;
	let generated = if crate::config_store::is_api_key_kind(kind) {
		crate::config_store::generate_api_keys(&mut request).map_err(resource_api_error)?
	} else {
		Vec::new()
	};
	let mut response = upsert_config_resources(&app, &auth, kind, request, None, create_only).await?;
	for (resource, key) in response.resources.iter_mut().zip(generated) {
		if let (Some(key), ResourceValue::Json(value)) = (key, &mut resource.value) {
			value["key"] = key.into();
		}
	}
	Ok(Json(response))
}

// Check the same pinned generation as the eventual write, including retries.
// Retained keys may still be revoked while their owner is suspended.
fn check_key_subjects(
	app: &App,
	rows: &[ConfigResource],
	writes: &[PreparedResource],
) -> Result<(), ErrorResponse> {
	if app.state.rbac.is_none()
		|| !writes
			.iter()
			.any(|r| r.kind == ConfigResourceKind::LlmApiKey)
	{
		return Ok(());
	}
	let dir = crate::rbac::Directory::read(rows)?;
	if writes
		.iter()
		.filter(|r| r.kind == ConfigResourceKind::LlmApiKey)
		.filter_map(|r| r.value.pointer("/scope/user").and_then(Value::as_str))
		.any(|user| dir.suspended.contains(user))
	{
		return Err(ErrorResponse::Status(
			StatusCode::FORBIDDEN,
			"Cannot write keys for suspended accounts".into(),
		));
	}
	Ok(())
}

// Hybrid budgets can reference file-owned attributes. Serialize validation and
// commits with changes to those attributes on this gateway.
async fn lock_file_or_budget(
	app: &App,
	kind: ConfigResourceKind,
) -> Option<tokio::sync::MutexGuard<'_, ()>> {
	if app.state.storage.mode == ConfigStoreMode::File || kind == ConfigResourceKind::LlmBudget {
		Some(app.state.config_reload_status.file_write.lock().await)
	} else {
		None
	}
}

async fn upsert_config_resources(
	app: &App,
	auth: &AuthorizationContext,
	kind: ConfigResourceKind,
	mut request: ConfigResourceUpsertRequest,
	expected: Option<i64>,
	create_only: bool,
) -> Result<UiConfigResourcesResponse, ErrorResponse> {
	if app.state.storage.mode == ConfigStoreMode::Hybrid && kind.settings_fields().is_some() {
		let file_config = read_file_config(app).await?;
		for resource in &mut request.resources {
			remove_file_owned_settings(kind, &file_config, &mut resource.value)?;
		}
	}
	let _writer = lock_file_or_budget(app, kind).await;
	if app.state.storage.mode == ConfigStoreMode::File {
		let mut prepared =
			crate::config_store::prepare_resources(kind, request).map_err(resource_api_error)?;
		let mut config = read_file_config(app).await?;
		for resource in &mut prepared {
			let old = crate::config_store::file_config_resource(&config, kind, &resource.id);
			let id = resource.id.clone();
			auth.authorize_write(resource, &id, old)?;
			ensure_absent(create_only, kind, &id, old.is_some())?;
			crate::config_store::upsert_file_config_resource(&mut config, resource, None)
				.map_err(resource_api_error)?;
		}
		persist_file_config(app, &config).await?;
		return Ok(UiConfigResourcesResponse {
			resources: prepared.into_iter().map(UiConfigResource::from).collect(),
		});
	}

	let store = app.config_resource_store()?;
	with_generation_retry(expected, || async {
		let mut prepared =
			crate::config_store::prepare_resources(kind, request.clone()).map_err(resource_api_error)?;
		let snapshot = store.snapshot(None).await.map_err(resource_api_error)?;
		audit::version(Some(snapshot.generation));
		audit::batch(&prepared);
		ensure_expected_generation(expected, snapshot.generation)?;
		let file_config = if create_only {
			Some(read_file_config(app).await?)
		} else {
			None
		};
		let mut seen = std::collections::HashSet::new();
		for resource in &mut prepared {
			let old = snapshot
				.resources
				.iter()
				.find(|old| old.kind == kind && old.id == resource.id);
			let id = resource.id.clone();
			let in_file = file_config.as_ref().is_some_and(|config| {
				crate::config_store::file_config_resource(config, kind, &id).is_some()
			});
			let repeated = !seen.insert(id.clone());
			auth.authorize_write(resource, &id, old.map(|old| &old.value))?;
			ensure_absent(create_only, kind, &id, old.is_some() || in_file || repeated)?;
		}

		check_key_subjects(app, &snapshot.resources, &prepared)?;
		let candidate = crate::config_store::apply_prepared_upsert(snapshot.resources, &prepared)
			.map_err(resource_api_error)?;
		validate_materialized_config(app, &candidate).await?;
		let pending = PendingWrite::begin(app).await;
		let response = store
			.upsert_prepared(prepared, Some(snapshot.generation))
			.await
			.map_err(resource_api_error)?;
		audit::version(response.generation);
		if response.changed() {
			pending.committed();
		}
		Ok(response.into())
	})
	.await
}

// Bind file edits to the exact budget, including nanodollars that Value
// cannot represent. In hybrid mode a delete and recreate can reuse revision 1.
fn file_budget_tag(value: &Value, precise: Option<&String>) -> anyhow::Result<String> {
	let bytes = serde_json::to_vec(&(value, precise))?;
	Ok(format!(
		r#""budget-file-{}""#,
		hex::encode(crate::crypto::digest::sha256(&bytes))
	))
}
fn stored_budget_tag(uid: Option<&str>, revision: Option<i64>) -> String {
	format!(
		r#""budget-db-{}-{}""#,
		uid.unwrap_or_default(),
		revision.unwrap_or_default()
	)
}

#[derive(Clone, Copy)]
enum ItemMatch<'a> {
	Any,
	Revision(i64),
	Budget(&'a str),
}

fn parse_if_match(headers: &HeaderMap) -> Result<Option<i64>, ErrorResponse> {
	let Some(value) = headers.get(axum::http::header::IF_MATCH) else {
		return Ok(None);
	};
	let value = value.to_str().unwrap_or_default().trim();
	if value == "*" {
		return Ok(None);
	}
	let value = value.strip_prefix("W/").unwrap_or(value).trim_matches('"');
	value.parse().map(Some).map_err(|_| {
		ErrorResponse::Status(
			StatusCode::BAD_REQUEST,
			"If-Match must be a revision".into(),
		)
	})
}

fn item_match(
	headers: &HeaderMap,
	kind: ConfigResourceKind,
) -> Result<ItemMatch<'_>, ErrorResponse> {
	if headers.get_all(axum::http::header::IF_MATCH).iter().count() > 1 {
		return Err(ErrorResponse::Status(
			StatusCode::BAD_REQUEST,
			"Expected one If-Match".into(),
		));
	}
	if kind == ConfigResourceKind::LlmBudget
		&& let Some(value) = headers
			.get(axum::http::header::IF_MATCH)
			.and_then(|h| h.to_str().ok())
		&& value.starts_with("\"budget-")
	{
		return Ok(ItemMatch::Budget(value));
	}
	Ok(parse_if_match(headers)?.map_or(ItemMatch::Any, ItemMatch::Revision))
}

// Numeric revisions apply only to database resources, as before.
async fn read_for_edit(
	app: &App,
	kind: ConfigResourceKind,
	id: &str,
	expected: ItemMatch<'_>,
) -> Result<Value, ErrorResponse> {
	let ItemMatch::Budget(tag) = expected else {
		return read_file_config(app).await;
	};
	let source = app.cfg()?.read_to_string().await?;
	let config = yaml::from_str(&source)?;
	let precise = crate::http::budget::amounts::precise_limits(&source)?;
	if let Some(old) = crate::config_store::file_config_resource(&config, kind, id)
		&& file_budget_tag(old, precise.get(id))? == tag
	{
		return Ok(config);
	}
	Err(resource_api_error(ConfigResourceError::StaleRevision(
		format!("{kind}/{id} was modified concurrently"),
	)))
}

/// Whether a collection write must only create resources: `If-None-Match: *`.
fn parse_if_none_match(headers: &HeaderMap) -> Result<bool, ErrorResponse> {
	let Some(value) = headers.get(axum::http::header::IF_NONE_MATCH) else {
		return Ok(false);
	};
	if value.to_str().unwrap_or_default().trim() == "*" {
		return Ok(true);
	}
	Err(ErrorResponse::Status(
		StatusCode::BAD_REQUEST,
		"If-None-Match must be *".into(),
	))
}

fn ensure_absent(
	create_only: bool,
	kind: ConfigResourceKind,
	id: &str,
	exists: bool,
) -> Result<(), ErrorResponse> {
	if create_only && exists {
		return Err(resource_api_error(ConfigResourceError::Conflict(format!(
			"{kind}/{id} already exists"
		))));
	}
	Ok(())
}

/// Rejects a write after a stale read. Writes require the generation of the snapshot `row` came
/// from, so `row` cannot change between this check and the write.
fn ensure_revision(
	if_match: ItemMatch<'_>,
	kind: ConfigResourceKind,
	id: &str,
	row: Option<&ConfigResource>,
) -> Result<(), ErrorResponse> {
	let stale = match (if_match, row) {
		(ItemMatch::Revision(revision), Some(row)) => row.revision != revision,
		(ItemMatch::Budget(tag), Some(row)) => {
			stored_budget_tag(row.uid.as_deref(), Some(row.revision)) != tag
		},
		(ItemMatch::Any, _) => false,
		(_, None) => true,
	};
	if stale {
		return Err(resource_api_error(ConfigResourceError::StaleRevision(
			format!("{kind}/{id} was modified concurrently"),
		)));
	}
	Ok(())
}

fn ensure_expected_generation(expected: Option<i64>, found: i64) -> Result<(), ErrorResponse> {
	match expected {
		Some(expected) if expected != found => Err(ErrorResponse::GenerationConflict(format!(
			"config store changed since generation {expected} (now {found})"
		))),
		_ => Ok(()),
	}
}

async fn update_config_resource(
	State(app): State<App>,
	Extension(auth): Extension<AuthorizationContext>,
	Path((kind, id)): Path<(String, String)>,
	headers: HeaderMap,
	Json(body): Json<Box<serde_json::value::RawValue>>,
) -> Result<Json<UiConfigResourcesResponse>, ErrorResponse> {
	app.ensure_writable()?;
	let kind = parse_api_kind(&kind)?;
	let mut resource: crate::config_store::ConfigResourceUpsert = resource_body(kind, &body, false)?;
	let if_match = item_match(&headers, kind)?;
	if app.state.storage.mode == ConfigStoreMode::Hybrid && kind.settings_fields().is_some() {
		remove_file_owned_settings(kind, &read_file_config(&app).await?, &mut resource.value)?;
	}
	let _writer = lock_file_or_budget(&app, kind).await;
	if app.state.storage.mode == ConfigStoreMode::File {
		return update_file_config_resource(&app, &auth, kind, &id, resource.value, if_match)
			.await
			.map(Json);
	}

	let store = app.config_resource_store()?;
	let is_policy = matches!(
		kind,
		ConfigResourceKind::LlmPolicy
			| ConfigResourceKind::McpPolicy
			| ConfigResourceKind::UiPolicy
			| ConfigResourceKind::FrontendPolicy
	);
	with_generation_retry(None, || async {
		let snapshot = store.snapshot(None).await.map_err(resource_api_error)?;
		let old = snapshot
			.resources
			.iter()
			.find(|old| old.kind == kind && old.id == id);
		audit::version(Some(snapshot.generation));
		audit::resource("update", kind, &id, &resource.value);
		ensure_revision(if_match, kind, &id, old)?;
		let mut prepared = prepare_stored_update(old, kind, &id, resource.value.clone())?;
		auth.authorize_write(&mut prepared, &id, old.map(|old| &old.value))?;

		if old.is_none() && !is_policy {
			let file_config = read_file_config(&app).await?;
			return Err(resource_api_error(
				if crate::config_store::file_config_resource(&file_config, kind, &id).is_some() {
					ConfigResourceError::Conflict(format!(
						"file-owned config resource cannot be updated in hybrid mode: {kind}/{id}"
					))
				} else {
					ConfigResourceError::NotFound(format!(
						"config resource not found: {kind}/{id}; create it with PUT /api/config/resources/{kind}"
					))
				},
			));
		}
		check_key_subjects(&app, &snapshot.resources, std::slice::from_ref(&prepared))?;
		let renamed = prepared.id != id;
		let candidate = if renamed {
			crate::config_store::apply_delete(snapshot.resources, kind, &id)
		} else {
			snapshot.resources
		};
		let candidate =
			crate::config_store::apply_prepared_upsert(candidate, std::slice::from_ref(&prepared))
				.map_err(resource_api_error)?;
		validate_materialized_config(&app, &candidate).await?;
		let pending = PendingWrite::begin(&app).await;
		let response = if renamed {
			store
				.rename_prepared(kind, &id, prepared, Some(snapshot.generation))
				.await
				.map_err(resource_api_error)?
		} else {
			store
				.upsert_prepared(vec![prepared], Some(snapshot.generation))
				.await
				.map_err(resource_api_error)?
		};
		audit::version(response.generation);
		if response.changed() {
			pending.committed();
		}
		Ok(response.into())
	})
	.await
	.map(Json)
}

async fn update_file_config_resource(
	app: &App,
	auth: &AuthorizationContext,
	kind: ConfigResourceKind,
	id: &str,
	value: Value,
	if_match: ItemMatch<'_>,
) -> Result<UiConfigResourcesResponse, ErrorResponse> {
	let mut config = read_for_edit(app, kind, id, if_match).await?;
	let mut prepared = match kind {
		ConfigResourceKind::LlmApiKey | ConfigResourceKind::IdentityApiKey => {
			crate::config_store::prepare_file_api_key_update(
				kind,
				id.to_string(),
				value,
				crate::config_store::file_api_key_created_at(&config, kind, id),
				crate::config_store::file_config_resource(&config, kind, id),
			)
			.map_err(resource_api_error)?
		},
		ConfigResourceKind::LlmPolicy
		| ConfigResourceKind::McpPolicy
		| ConfigResourceKind::UiPolicy
		| ConfigResourceKind::FrontendPolicy => {
			crate::config_store::prepare_policy_upsert(kind, id.to_string(), value)
				.map_err(resource_api_error)?
		},
		_ => crate::config_store::prepare_resource(kind, value).map_err(resource_api_error)?,
	};
	auth.authorize_write(
		&mut prepared,
		id,
		crate::config_store::file_config_resource(&config, kind, id),
	)?;
	crate::config_store::upsert_file_config_resource(&mut config, &prepared, Some(id))
		.map_err(resource_api_error)?;
	persist_file_config(app, &config).await?;
	Ok(UiConfigResourcesResponse {
		resources: vec![UiConfigResource::from(prepared)],
	})
}

fn prepare_stored_update(
	existing: Option<&ConfigResource>,
	kind: ConfigResourceKind,
	id: &str,
	value: Value,
) -> Result<PreparedResource, ErrorResponse> {
	match kind {
		ConfigResourceKind::LlmApiKey | ConfigResourceKind::IdentityApiKey => {
			let existing = existing.ok_or_else(|| {
				resource_api_error(ConfigResourceError::NotFound(format!(
					"config resource not found: {kind}/{id}"
				)))
			})?;
			let created_at = crate::config_store::api_key_created_at(&existing.value)
				.or_else(|| Some(existing.created_at.timestamp()));
			crate::config_store::prepare_api_key_update(
				kind,
				id.to_string(),
				value,
				created_at,
				Some(&existing.value),
			)
			.map_err(resource_api_error)
		},
		ConfigResourceKind::LlmPolicy
		| ConfigResourceKind::McpPolicy
		| ConfigResourceKind::UiPolicy
		| ConfigResourceKind::FrontendPolicy => {
			crate::config_store::prepare_policy_upsert(kind, id.to_string(), value)
				.map_err(resource_api_error)
		},
		_ => crate::config_store::prepare_resource(kind, value).map_err(resource_api_error),
	}
}

fn remove_file_owned_settings(
	kind: ConfigResourceKind,
	file_config: &Value,
	value: &mut Value,
) -> Result<(), ErrorResponse> {
	let value = value.as_object_mut().ok_or_else(|| {
		resource_api_error(ConfigResourceError::InvalidRequest(format!(
			"{kind} resources must be objects"
		)))
	})?;
	let id = match value.get("endpoint").and_then(Value::as_str) {
		Some(endpoint) if kind == ConfigResourceKind::McpSettings => endpoint.to_string(),
		_ => "default".to_string(),
	};
	let (_, fields) = crate::config_store::settings_scope(kind, &id);
	let file_settings = crate::config_store::file_settings(file_config, kind, &id);
	for &field in fields {
		let Some(file_value) = file_settings.and_then(|settings| settings.get(field)) else {
			continue;
		};
		if value.get(field).is_some_and(|value| value != file_value) {
			return Err(resource_api_error(ConfigResourceError::Conflict(format!(
				"file-owned {kind}/{id} field cannot be updated in hybrid mode: {field}"
			))));
		}
		value.remove(field);
	}
	Ok(())
}

async fn delete_config_resource(
	Extension(auth): Extension<AuthorizationContext>,
	State(app): State<App>,
	Path((kind, id)): Path<(String, String)>,
	headers: HeaderMap,
) -> Result<Json<Value>, ErrorResponse> {
	app.ensure_writable()?;
	let kind = parse_api_kind(&kind)?;
	let if_match = item_match(&headers, kind)?;
	if app.state.storage.mode == ConfigStoreMode::File {
		let _writer = app.state.config_reload_status.file_write.lock().await;
		let mut config = read_for_edit(&app, kind, &id, if_match).await?;
		if let Some(old) = crate::config_store::file_config_resource(&config, kind, &id) {
			auth.require_manage(kind, &id, old)?;
		}
		if !crate::config_store::delete_file_config_resource(&mut config, kind, &id)
			.map_err(resource_api_error)?
		{
			return Err(resource_api_error(ConfigResourceError::NotFound(format!(
				"config resource not found: {kind}/{id}"
			))));
		}
		persist_file_config(&app, &config).await?;
		return Ok(Json(
			serde_json::json!({"status": "success", "message": "Configuration resource deleted successfully"}),
		));
	}

	let store = app.config_resource_store()?;
	with_generation_retry(None, || async {
		let snapshot = store.snapshot(None).await.map_err(resource_api_error)?;
		let Some(old) = snapshot
			.resources
			.iter()
			.find(|resource| resource.kind == kind && resource.id == id)
		else {
			return Err(resource_api_error(ConfigResourceError::NotFound(format!(
				"config resource not found: {kind}/{id}"
			))));
		};
		audit::version(Some(snapshot.generation));
		auth.require_manage(kind, &id, &old.value)?;
		audit::resource("delete", kind, &id, &old.value);
		ensure_revision(if_match, kind, &id, Some(old))?;
		let candidate = crate::config_store::apply_delete(snapshot.resources, kind, &id);
		validate_materialized_config(&app, &candidate).await?;
		let pending = PendingWrite::begin(&app).await;
		let generation = store
			.delete(kind, &id, Some(snapshot.generation))
			.await
			.map_err(resource_api_error)?;
		audit::version(Some(generation));
		pending.committed();
		Ok(generation)
	})
	.await?;
	Ok(Json(serde_json::json!({
		"status": "success",
		"message": "Configuration resource deleted successfully",
	})))
}

async fn validate_materialized_config(
	app: &App,
	resources: &[crate::config_store::ConfigResource],
) -> Result<(), ErrorResponse> {
	let base = app.cfg()?.read_to_string().await?;
	let config_content =
		crate::config_store::materialize_runtime_config(base.as_str(), resources.to_vec())
			.map_err(resource_api_error)?;
	validate_config_in_task(app, config_content)
		.await
		.map_err(|err| ErrorResponse::Status(StatusCode::UNPROCESSABLE_ENTITY, err.to_string()))?;
	Ok(())
}

async fn validate_config_in_task(app: &App, config: String) -> anyhow::Result<()> {
	let state = app.state.clone();
	let resources = crate::resource_manager::ResourceFetcher::cached_or_direct(
		app.resource_manager.clone(),
		state.file_access.clone(),
	);
	let gateway = state.gateway();

	// Boxing these futures keeps their state on the heap, but each nested `poll` still adds its
	// native stack frame to the gateway and HTTP frames already handling this request. In debug
	// builds the generated config-conversion frames are particularly large, so start a new task to
	// have Tokio poll the conversion from the scheduler root instead.
	tokio::spawn(async move {
		crate::types::local::NormalizedLocalConfig::from_expanded(&state, &resources, gateway, config)
			.await
			.map(|_| ())
	})
	.await??;
	Ok(())
}

fn resource_api_error(err: impl Into<anyhow::Error>) -> ErrorResponse {
	let err = err.into();
	let message = err.to_string();
	let status = match err.downcast_ref::<ConfigResourceError>() {
		Some(ConfigResourceError::InvalidRequest(_)) => StatusCode::BAD_REQUEST,
		Some(ConfigResourceError::Conflict(_)) => StatusCode::CONFLICT,
		Some(ConfigResourceError::NotFound(_)) => StatusCode::NOT_FOUND,
		Some(ConfigResourceError::GenerationConflict { .. }) => {
			return ErrorResponse::GenerationConflict(message);
		},
		Some(ConfigResourceError::StaleRevision(_)) => StatusCode::PRECONDITION_FAILED,
		None => StatusCode::INTERNAL_SERVER_ERROR,
	};
	ErrorResponse::Status(status, message)
}

const MAX_GENERATION_ATTEMPTS: usize = 3;

async fn with_generation_retry<T, F, Fut>(
	expected: Option<i64>,
	mut attempt: F,
) -> Result<T, ErrorResponse>
where
	F: FnMut() -> Fut,
	Fut: Future<Output = Result<T, ErrorResponse>>,
{
	let mut remaining = if expected.is_some() {
		0
	} else {
		MAX_GENERATION_ATTEMPTS - 1
	};
	loop {
		match attempt().await {
			Err(ErrorResponse::GenerationConflict(message)) if remaining > 0 => {
				remaining -= 1;
				debug!("{message}; retrying config write against a fresh snapshot");
			},
			other => return other,
		}
	}
}

async fn refresh_base_costs(
	State(app): State<App>,
	Extension(auth): Extension<AuthorizationContext>,
) -> Result<Json<Value>, ErrorResponse> {
	app.ensure_writable()?;
	let configured_file = app.state.model_catalog.sources.iter().find_map(|source| {
		if let crate::ModelCatalogSource::File { file } = source {
			Some(file)
		} else {
			None
		}
	});
	if configured_file.is_none() && app.state.storage.mode == ConfigStoreMode::Hybrid {
		let refreshed = crate::llm::catalog::refresh::fetch_base_catalog().await?;
		let store = app.config_resource_store()?;
		// Re-read and merge on every retry so concurrent custom-cost edits are preserved.
		with_generation_retry(None, || async {
			let snapshot = store.snapshot(None).await.map_err(resource_api_error)?;
			let mut value = snapshot
				.resources
				.iter()
				.find(|resource| resource.kind == ConfigResourceKind::ModelCatalog)
				.map(|resource| resource.value.clone())
				.unwrap_or_else(|| serde_json::json!({}));
			let object = value.as_object_mut().ok_or_else(|| {
				resource_api_error(anyhow::anyhow!("modelCatalog resource must be an object"))
			})?;
			object.insert(
				"base".to_string(),
				serde_json::to_value(&refreshed.catalog)
					.map_err(|err| ErrorResponse::Anyhow(err.into()))?,
			);
			upsert_config_resources(
				&app,
				&auth,
				ConfigResourceKind::ModelCatalog,
				ConfigResourceUpsertRequest {
					resources: vec![crate::config_store::ConfigResourceUpsert { value }],
				},
				Some(snapshot.generation),
				false,
			)
			.await
			.map(|_| ())
		})
		.await?;
		return serde_json::to_value(refreshed)
			.map(Json)
			.map_err(|err| ErrorResponse::Anyhow(err.into()));
	}
	app.ensure_file_writable()?;
	let _writer = app.state.config_reload_status.file_write.lock().await;
	let base_costs_file = if let Some(file) = configured_file {
		file.clone()
	} else {
		let config_source = app.cfg()?;
		let file_path = match &config_source {
			ConfigSource::File(path) => path,
			ConfigSource::Static(_) => {
				return Err(ErrorResponse::String(
					"Cannot refresh base costs for static config".to_string(),
				));
			},
		};
		let dir = file_path.parent().ok_or_else(|| {
			ErrorResponse::String(format!(
				"config file has no parent: {}",
				file_path.display()
			))
		})?;
		dir.join(BASE_COSTS_FILE)
	};

	let refreshed = crate::llm::catalog::refresh::refresh_base_catalog(
		&base_costs_file,
		configured_file.map(|_| app.model_catalog.as_ref()),
	)
	.await?;

	let mut response =
		serde_json::to_value(refreshed).map_err(|e| ErrorResponse::Anyhow(e.into()))?;
	if configured_file.is_none()
		&& let Value::Object(fields) = &mut response
	{
		fields.insert(
			"file".to_string(),
			Value::String(base_costs_file.to_string_lossy().to_string()),
		);
	}
	Ok(Json(response))
}

async fn cost_catalog(State(app): State<App>) -> Response {
	let snapshot = app.model_catalog.snapshot();
	Json(snapshot.catalog()).into_response()
}

async fn cost_models(
	State(app): State<App>,
) -> Result<Json<crate::llm::catalog::ModelCatalogModels>, ErrorResponse> {
	Ok(Json(app.model_catalog.list_models()))
}

#[derive(serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct WindowQuery {
	rolling: Option<String>,
}

async fn preview_budget_window(Query(q): Query<WindowQuery>) -> Result<Json<Value>, ErrorResponse> {
	let Some(text) = q.rolling else {
		return Ok(Json(
			serde_json::json!({"start":0,"end":null,"timeZone":"UTC"}),
		));
	};
	let invalid = || ErrorResponse::Status(StatusCode::BAD_REQUEST, "Invalid rolling window".into());
	let duration = agent_core::durfmt::parse(&text).map_err(|_| invalid())?;
	if duration.as_millis() == 0 {
		return Err(invalid());
	}
	let (start, end) =
		crate::http::budget::budget_window(Utc::now(), duration).map_err(|_| invalid())?;
	Ok(Json(
		serde_json::json!({"start":start.timestamp_millis(),"end":end.timestamp_millis(),"timeZone":"UTC"}),
	))
}

#[derive(serde::Deserialize)]
#[serde(rename_all = "camelCase")]
struct BudgetStatusQuery {
	api_key_name: Option<String>,
}

fn private_admin_address(address: &crate::Address) -> bool {
	use crate::Address;
	match address {
		Address::Off => false,
		Address::Localhost(..) | Address::UnixSocket(_) => true,
		Address::SocketAddr(socket) => socket.ip().is_loopback(),
	}
}

async fn reset_budget(
	Extension(auth): Extension<AuthorizationContext>,
	State(app): State<App>,
	headers: HeaderMap,
	Json(target): Json<crate::http::budget::ResetScope>,
) -> Result<Json<Value>, ErrorResponse> {
	let kind = ConfigResourceKind::LlmBudget;
	let ItemMatch::Budget(version) = item_match(&headers, kind)? else {
		return Err(ErrorResponse::Status(
			StatusCode::PRECONDITION_REQUIRED,
			"Refresh the budget before resetting usage".into(),
		));
	};
	let stale = || {
		ErrorResponse::Status(
			StatusCode::PRECONDITION_FAILED,
			"Budget or window changed. Refresh and try again.".into(),
		)
	};
	let policy = &app.state.budget_policy;
	let active = policy.active_attributes();
	// Reuse the same filtered resources as the UI. Only a manage grant produces a
	// reset version. Neither a subject supplied by the caller nor a view grant suffices.
	let list = list_resources(&app, &auth, Some(kind), false).await?;
	let mut rows = list.resources.iter().filter(|r| r.id == target.name);
	let row = rows.next().ok_or_else(access::denied)?;
	let tag = row.reset_version.as_deref().ok_or_else(access::denied)?;
	if rows.next().is_some()
		|| tag != version
		|| !row.budget_status.iter().chain(&row.budget_scopes).any(|s| {
			s.subject.as_ref() == Some(&target.subject)
				&& !s.window.expired
				&& s.window.start == target.window_start
		}) {
		return Err(stale());
	}
	if !policy.reset_scope(&target, &active).await? {
		return Err(stale());
	}
	Ok(Json(serde_json::json!({"reset":true})))
}

async fn budget_status(
	Extension(auth): Extension<AuthorizationContext>,
	State(app): State<App>,
	Query(query): Query<BudgetStatusQuery>,
	admin: Option<Extension<AdminListener>>,
	stores: Option<Extension<crate::store::Stores>>,
) -> Result<Json<crate::http::budget::BudgetStatusResponse>, ErrorResponse> {
	let mut status = app
		.state
		.budget_policy
		.status(query.api_key_name.as_deref())?;
	// Only the private admin listener may inspect native budgets. Configured
	// public UI listeners and per-key queries keep their existing scope.
	if admin.is_some()
		&& private_admin_address(&app.state.admin_addr)
		&& auth.permissions.is_none()
		&& query.api_key_name.is_none()
		&& let Some(Extension(stores)) = stores
	{
		let policies = stores.binds.read().budget_policies();
		app
			.state
			.budget_policy
			.append_native_status(&mut status, &policies);
	}
	if let Some(p) = &auth.permissions {
		// Legacy per-key counters have no verified budget subject. Never infer
		// ownership from the API key's display name.
		status
			.budgets
			.retain(|b| p.allows("llm.budget", management::Access::View, Some(&b.name), None));
	}
	Ok(Json(status))
}

#[derive(serde::Deserialize)]
struct CelRequest {
	expression: String,
	#[serde(default)]
	data: Option<serde_json::Value>,
}

#[derive(serde::Serialize)]
struct CelResponse {
	result: Option<serde_json::Value>,
	error: Option<String>,
}

async fn handle_cel(Json(request): Json<CelRequest>) -> Response {
	// Compile the expression
	let expression = match cel::Expression::new_strict(&request.expression) {
		Ok(expr) => expr,
		Err(e) => {
			let resp = CelResponse {
				result: None,
				error: Some(format!("Failed to compile expression: {}", e)),
			};
			return (StatusCode::BAD_REQUEST, Json(resp)).into_response();
		},
	};

	// Deserialize the input data or use empty data if not provided
	let executor_serde: ExecutorSerde = match request.data {
		Some(data) => match serde_json::from_value(data) {
			Ok(serde) => serde,
			Err(e) => {
				let resp = CelResponse {
					result: None,
					error: Some(format!("Failed to parse input data: {}", e)),
				};
				return (StatusCode::BAD_REQUEST, Json(resp)).into_response();
			},
		},
		_ => ExecutorSerde::default(),
	};

	// Create the executor and evaluate the expression
	let executor = executor_serde.as_executor();
	let resp = match executor.eval(&expression) {
		Ok(value) => match value.json() {
			Ok(json) => CelResponse {
				result: Some(json),
				error: None,
			},
			Err(e) => CelResponse {
				result: None,
				error: Some(format!("Failed to convert result to JSON: {}", e)),
			},
		},
		Err(e) => CelResponse {
			result: None,
			error: Some(format!("Evaluation error: {}", e)),
		},
	};

	(StatusCode::OK, Json(resp)).into_response()
}

async fn search_logs(
	Extension(auth): Extension<AuthorizationContext>,
	Json(mut request): Json<crate::telemetry::log_store::SearchRequest>,
) -> Result<Json<crate::telemetry::log_store::SearchResponse>, ErrorResponse> {
	auth.limit_logs("logs", &mut request.filters)?;
	crate::telemetry::log_store::search(request)
		.await
		.map(Json)
		.map_err(ErrorResponse::Anyhow)
}

async fn get_log(
	Extension(auth): Extension<AuthorizationContext>,
	Json(request): Json<crate::telemetry::log_store::GetRequest>,
) -> Result<Json<crate::telemetry::log_store::GetResponse>, ErrorResponse> {
	let mut result = crate::telemetry::log_store::get(request)
		.await
		.map_err(ErrorResponse::Anyhow)?;
	if let Some(p) = &auth.permissions {
		result.log = result.log.filter(|row| {
			let owner = row
				.attributes
				.as_ref()
				.and_then(|a| a.get("agentgateway.user"))
				.and_then(Value::as_str);
			p.allows("logs", management::Access::View, None, owner)
		});
	}
	Ok(Json(result))
}

async fn analytics_summary(
	Extension(auth): Extension<AuthorizationContext>,
	Json(mut request): Json<crate::telemetry::log_store::AnalyticsSummaryRequest>,
) -> Result<Json<crate::telemetry::log_store::AnalyticsSummaryResponse>, ErrorResponse> {
	auth.limit_logs("analytics", &mut request.filters)?;
	crate::telemetry::log_store::analytics_summary(request)
		.await
		.map(Json)
		.map_err(ErrorResponse::Anyhow)
}

async fn tail_logs(
	Extension(auth): Extension<AuthorizationContext>,
	Json(mut request): Json<crate::telemetry::log_store::TailRequest>,
) -> Result<Sse<ReceiverStream<Result<Event, std::convert::Infallible>>>, ErrorResponse> {
	auth.limit_logs("logs", &mut request.filters)?;
	if !crate::telemetry::log_store::enabled() {
		return Err(ErrorResponse::String(
			crate::telemetry::log_store::STORE_DISABLED.to_string(),
		));
	}
	let mut cursor = request
		.cursor
		.clone()
		.or_else(|| Some(crate::telemetry::log_store::encode_cursor(Utc::now(), "")));
	request.limit = Some(request.limit.unwrap_or(100).clamp(1, 500));

	let (tx, rx) = mpsc::channel(32);
	tokio::spawn(async move {
		let mut poll = tokio::time::interval(Duration::from_secs(1));
		let mut heartbeat = tokio::time::interval(Duration::from_secs(15));
		loop {
			tokio::select! {
				_ = poll.tick() => {
					let mut batch_request = request.clone();
					batch_request.cursor = cursor.clone();
					match crate::telemetry::log_store::tail(batch_request).await {
						Ok(response) => {
							for log in response.logs {
								let next = crate::telemetry::log_store::encode_cursor(log.completed_at, &log.id);
								cursor = Some(next.clone());
								let event = crate::telemetry::log_store::TailEvent {
									entry: log,
									cursor: next,
								};
								let Ok(data) = serde_json::to_string(&event) else {
									continue;
								};
								if tx.send(Ok(Event::default().event("log").data(data))).await.is_err() {
									return;
								}
							}
							if let Some(next) = response.next_cursor {
								cursor = Some(next);
							}
						},
						Err(err) => {
							let event = Event::default()
								.event("error")
								.data(serde_json::json!({ "message": err.to_string() }).to_string());
							let _ = tx.send(Ok(event)).await;
							return;
						},
					}
				},
				_ = heartbeat.tick() => {
					if tx.send(Ok(Event::default().event("heartbeat").data("{}"))).await.is_err() {
						return;
					}
				},
			}
		}
	});

	Ok(Sse::new(ReceiverStream::new(rx)))
}

#[cfg(test)]
mod tests {
	use super::*;
	use crate::client::{self, Client};

	#[tokio::test]
	async fn standalone_budget_window_preview() {
		let preview = |rolling: Option<&str>| {
			preview_budget_window(Query(WindowQuery {
				rolling: rolling.map(str::to_owned),
			}))
		};
		assert!(preview(None).await.unwrap().0["end"].is_null());
		let day = preview(Some("24h")).await.unwrap().0;
		let start = day["start"].as_i64().unwrap();
		assert_eq!(start % 86400000, 0);
		assert_eq!(day["end"].as_i64().unwrap(), start + 86400000);
		for invalid in ["0s", "-1h", "nope"] {
			assert!(preview(Some(invalid)).await.is_err());
		}
	}

	#[test]
	fn native_budget_status_requires_private_admin_address() {
		for address in ["off", "0.0.0.0:15000", "[::]:15000", "10.1.2.3:15000"] {
			assert!(!private_admin_address(
				&crate::Address::new(true, address).unwrap()
			));
		}
		for address in [
			"localhost:15000",
			"127.0.0.1:15000",
			"[::1]:15000",
			"unix:/tmp/admin.sock",
		] {
			assert!(private_admin_address(
				&crate::Address::new(true, address).unwrap()
			));
		}
	}

	fn status_of(err: ErrorResponse) -> StatusCode {
		err.into_response().status()
	}

	#[test]
	fn a_stale_internal_snapshot_is_a_conflict_and_a_current_one_is_not() {
		assert!(ensure_expected_generation(None, 7).is_ok());
		assert!(ensure_expected_generation(Some(7), 7).is_ok());

		let err = ensure_expected_generation(Some(6), 7).expect_err("stale pin");
		assert!(
			matches!(err, ErrorResponse::GenerationConflict(_)),
			"a stale pin must be distinguishable from other conflicts"
		);
		assert_eq!(status_of(err), StatusCode::CONFLICT);
	}

	#[tokio::test]
	async fn an_unpinned_write_retries_a_generation_conflict() {
		let attempts = std::cell::Cell::new(0);
		let result = with_generation_retry(None, || async {
			attempts.set(attempts.get() + 1);
			if attempts.get() < 3 {
				return Err(ErrorResponse::GenerationConflict("stale".to_string()));
			}
			Ok(attempts.get())
		})
		.await;
		assert_eq!(result.expect("eventually succeeds"), 3);
		assert_eq!(attempts.get(), 3);
	}

	#[tokio::test]
	async fn generation_retries_are_bounded() {
		let attempts = std::cell::Cell::new(0);
		let result: Result<(), _> = with_generation_retry(None, || async {
			attempts.set(attempts.get() + 1);
			Err(ErrorResponse::GenerationConflict("stale".to_string()))
		})
		.await;
		assert!(result.is_err());
		assert_eq!(attempts.get(), MAX_GENERATION_ATTEMPTS);
	}

	#[tokio::test]
	async fn an_internal_snapshot_conflict_is_returned_to_the_outer_retry() {
		let attempts = std::cell::Cell::new(0);
		let result: Result<(), _> = with_generation_retry(Some(7), || async {
			attempts.set(attempts.get() + 1);
			Err(ErrorResponse::GenerationConflict("stale".to_string()))
		})
		.await;
		assert!(result.is_err());
		assert_eq!(attempts.get(), 1);
	}

	#[tokio::test]
	async fn other_conflicts_are_not_retried() {
		let attempts = std::cell::Cell::new(0);
		let result: Result<(), _> = with_generation_retry(None, || async {
			attempts.set(attempts.get() + 1);
			Err(ErrorResponse::Status(
				StatusCode::CONFLICT,
				"config resource already exists".to_string(),
			))
		})
		.await;
		assert!(result.is_err());
		assert_eq!(attempts.get(), 1);
	}

	#[test]
	fn scoped_key_owner_follows_the_member_even_on_admin_writes() {
		let old = serde_json::json!({"metadata":{"agentgateway.dev/owner":"previous"}});
		for previous in [None, Some(&old)] {
			let mut key = PreparedResource {
				kind: ConfigResourceKind::LlmApiKey,
				id: "id".into(),
				value: serde_json::json!({"scope":{"organization":"o","workspace":"w","user":"alice"}}),
			};
			AuthorizationContext {
				user: Some("operator".into()),
				legacy_directory: true,
				..Default::default()
			}
			.authorize_write(&mut key, "id", previous)
			.unwrap();
			assert_eq!(key.value["metadata"]["agentgateway.dev/owner"], "alice");
		}
	}

	#[tokio::test]
	async fn management_filters_collections_and_mutations() {
		let dir = tempfile::tempdir().unwrap();
		let path = dir.path().join("config.yaml");
		fs_err::write(&path, "routes:\n- name: private\n- name: public\n").unwrap();
		let mut app = test_app(false);
		let state = Arc::get_mut(&mut app.state).unwrap();
		state.xds.local_config = Some(ConfigSource::File(path.clone()));
		let config: management::LocalRbacConfig = crate::yaml::from_str(
			r#"
mode: fine-grained
policies:
- name: tenant
  subjects: [{user: alice}]
  grants:
  - resource: traffic.route
    access: manage
    scope: {names: [public]}
"#,
		)
		.unwrap();
		let mut runtime = RuntimeConfigInfo::default();
		runtime.management = config.compile(None).unwrap();
		state.config_reload_status.record_success(runtime, None);
		state
			.config_reload_status
			.record_failure("sensitive reload detail".into());
		let router = router(
			app.state,
			app.model_catalog,
			None,
			app.resource_manager,
			&TEST_UI_ASSETS,
		);
		let mut req = axum::extract::Request::builder()
			.uri("/api/runtime")
			.body(axum::body::Body::empty())
			.unwrap();
		req.extensions_mut().insert(crate::http::jwt::Claims {
			inner: serde_json::json!({"sub":"unmapped"})
				.as_object()
				.unwrap()
				.clone(),
			jwt: "fixture".into(),
		});
		let response = router.clone().oneshot(req).await.unwrap();
		assert_eq!(response.status(), StatusCode::OK);
		let bytes = axum::body::to_bytes(response.into_body(), 65536)
			.await
			.unwrap();
		let data: Value = serde_json::from_slice(&bytes).unwrap();
		assert_eq!(data["user"]["subject"], "unmapped");
		for path in [
			"/modelHints",
			"/config",
			"/configReload/lastError",
			"/ui/clientSetup",
		] {
			assert!(data.pointer(path).is_none_or(Value::is_null), "{path}");
		}
		for (method, path, admin, expected) in [
			("GET", "/api/config/resources/traffic.route", false, 200),
			("GET", "/api/config/resources", false, 200),
			("GET", "/api/config/resources/llm.apiKey", false, 403),
			("GET", "/api/config/raw", false, 403),
			(
				"DELETE",
				"/api/config/resources/traffic.route/private",
				false,
				403,
			),
			("GET", "/api/config/resources/traffic.route", true, 200),
		] {
			let mut req = axum::extract::Request::builder()
				.method(method)
				.uri(path)
				.body(axum::body::Body::empty())
				.unwrap();
			if admin {
				req.extensions_mut().insert(AdminListener);
			}
			req.extensions_mut().insert(crate::http::jwt::Claims {
				inner: serde_json::json!({"sub":"alice"})
					.as_object()
					.unwrap()
					.clone(),
				jwt: "fixture".into(),
			});
			let response = router.clone().oneshot(req).await.unwrap();
			assert_eq!(response.status().as_u16(), expected, "{method} {path}");
			if expected == 200 {
				let body = axum::body::to_bytes(response.into_body(), 8192)
					.await
					.unwrap();
				let body = String::from_utf8(body.to_vec()).unwrap();
				assert!(body.contains("public"), "{body}");
				assert_eq!(body.contains("private"), admin, "{body}");
				if !admin && path.ends_with("traffic.route") {
					let rows: Value = serde_json::from_str(&body).unwrap();
					assert_eq!(rows["resources"][0]["editable"], true, "{body}");
				}
			}
		}
		assert!(fs_err::read_to_string(path).unwrap().contains("private"));
	}

	pub(super) fn test_app(read_only: bool) -> App {
		let mut config =
			crate::config::parse_config("{}".to_string(), None).expect("parse default config");
		config
			.config_reload_status
			.record_success(RuntimeConfigInfo::default(), None);
		if read_only {
			config.storage.mode = ConfigStoreMode::ReadOnly;
		}
		let client = Client::new(
			&client::Config {
				resolver_cfg: hickory_resolver::config::ResolverConfig::default(),
				resolver_opts: hickory_resolver::config::ResolverOpts::default(),
				max_ttl: None,
			},
			None,
			crate::BackendConfig::default(),
			None,
		);
		App {
			state: Arc::new(config),
			config_resource_store: None,
			resource_manager: crate::resource_manager::ResourceManager::new(client)
				.expect("resource manager"),
			model_catalog: Arc::new(crate::llm::catalog::ModelCatalog::default()),
		}
	}

	#[tokio::test(start_paused = true)]
	async fn saved_api_key_survives_reload_errors() {
		let dir = tempfile::tempdir().unwrap();
		let path = dir.path().join("config.yaml");
		let mut app = test_app(false);
		Arc::get_mut(&mut app.state).unwrap().xds.local_config = Some(ConfigSource::File(path.clone()));
		for status in [
			StatusCode::INTERNAL_SERVER_ERROR,
			StatusCode::GATEWAY_TIMEOUT,
		] {
			fs_err::write(&path, "{}").unwrap();
			let router = router(
				app.state.clone(),
				app.model_catalog.clone(),
				None,
				app.resource_manager.clone(),
				&EMPTY_ASSETS_DIR,
			);
			let request =
				axum::extract::Request::put("/api/config/resources/llm.apiKey?waitForReload=true")
					.header("content-type", "application/json")
					.body(axum::body::Body::from(
						r#"{"resources":[{"value":{"metadata":{"name":"test"}}}]}"#,
					))
					.unwrap();
			let write = tokio::spawn(router.oneshot(request));
			if status == StatusCode::INTERNAL_SERVER_ERROR {
				while !write.is_finished() {
					if let Some(waiter) = app.state.config_reload_status.waiters.lock().await.pop() {
						waiter.send(Err("reload failed".into())).unwrap();
						break;
					}
					tokio::task::yield_now().await;
				}
			}
			let response = write.await.unwrap().unwrap();
			assert_eq!(response.status(), status);
			let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
				.await
				.unwrap();
			let body: Value = serde_json::from_slice(&bytes).unwrap();
			assert!(body["error"].is_string(), "{body}");
			let resource = &body["response"]["resources"][0];
			assert!(resource["id"].is_string());
			assert!(
				resource["value"]["key"]
					.as_str()
					.is_some_and(|key| !key.is_empty())
			);
		}
	}

	#[tokio::test]
	async fn scoped_directory_page() {
		let mut app = test_app(false);
		let state = Arc::get_mut(&mut app.state).unwrap();
		state.storage.mode = ConfigStoreMode::Hybrid;
		state.rbac =
			Some(serde_json::from_value(serde_json::json!({"issuer":"https://idp.example"})).unwrap());
		let pg = std::env::var("AGW_TEST_DIRECTORY_URL").ok();
		let store = crate::config_store::setup(&crate::database::DatabaseConfig {
			url: pg.clone().unwrap_or_else(|| "sqlite::memory:".into()),
			max_connections: Some(2),
		})
		.await
		.unwrap();
		let pool = store.pool();
		let router = router(
			app.state,
			app.model_catalog,
			Some(store),
			app.resource_manager,
			&EMPTY_ASSETS_DIR,
		);
		let send = |sub: &str, params: &str| {
			let claims =
				serde_json::json!({"iss":"https://idp.example","sub":sub,"preferred_username":"u"});
			let req = axum::extract::Request::get(format!("/api/config/access/directory?{params}"))
				.extension(crate::http::jwt::Claims {
					inner: claims.as_object().unwrap().clone(),
					jwt: "fixture".into(),
				})
				.body(axum::body::Body::empty())
				.unwrap();
			router.clone().oneshot(req)
		};
		let result = send("u", "kind=members&organization=a&limit=1&offset=1")
			.await
			.unwrap();
		if pg.is_none() {
			assert_eq!(result.status(), StatusCode::NOT_FOUND);
			return;
		}
		assert_eq!(result.status(), StatusCode::OK);
		let bytes = axum::body::to_bytes(result.into_body(), 4096)
			.await
			.unwrap();
		let page: Value = serde_json::from_slice(&bytes).unwrap();
		assert_eq!(page["total"], 2);
		assert_eq!(page["items"][0]["id"], "v");
		assert_eq!(
			send("v", "kind=members").await.unwrap().status(),
			StatusCode::FORBIDDEN
		);
		assert_eq!(
			send("u", "kind=workspaces&limit=0").await.unwrap().status(),
			StatusCode::BAD_REQUEST
		);
		let crate::database::DatabasePool::Postgres(pool) = pool else {
			unreachable!()
		};
		let mut lock = pool.begin().await.unwrap();
		sqlx::query("LOCK TABLE agw_directory_members IN ACCESS EXCLUSIVE MODE")
			.execute(&mut *lock)
			.await
			.unwrap();
		let blocked = tokio::time::timeout(Duration::from_secs(13), send("u", "kind=members"))
			.await
			.unwrap()
			.unwrap();
		assert_eq!(blocked.status(), StatusCode::SERVICE_UNAVAILABLE);
		lock.rollback().await.unwrap();
		assert_eq!(
			send("u", "kind=members").await.unwrap().status(),
			StatusCode::OK
		);
	}

	#[tokio::test]
	async fn audit_filters_denials_without_recording_secrets() {
		let mut app = test_app(false);
		let state = Arc::get_mut(&mut app.state).unwrap();
		state.storage.mode = ConfigStoreMode::Hybrid;
		state.rbac=Some(serde_json::from_value(serde_json::json!({"issuer":"issuer","policies":[{"name":"inspect","subjects":[{"group":"auditors"}],"grants":[{"resource":"audit","access":"view"}]}]})).unwrap());
		let store = crate::config_store::setup(&crate::database::DatabaseConfig {
			url: "sqlite::memory:".into(),
			max_connections: Some(1),
		})
		.await
		.unwrap();
		let router = router(
			app.state,
			app.model_catalog,
			Some(store),
			app.resource_manager,
			&EMPTY_ASSETS_DIR,
		);
		let send = |method: &str, uri: &str, body: &'static str, auditor: bool| {
			let groups = if auditor { vec!["auditors"] } else { vec![] };
			let claims = serde_json::json!({"iss":"issuer","sub":"subject","groups":groups});
			let req = axum::extract::Request::builder()
				.method(method)
				.uri(uri)
				.header("content-type", "application/json")
				.header("authorization", "Bearer token-marker")
				.header("if-match", "99999")
				.extension(crate::http::jwt::Claims {
					inner: claims.as_object().unwrap().clone(),
					jwt: "token-marker".into(),
				})
				.body(axum::body::Body::from(body))
				.unwrap();
			router.clone().oneshot(req)
		};
		let denied=send(
"PUT",
"/api/config/access",
r#"{"action":"issueKey","name":"secret-marker","scope":{"organization":"org","workspace":"space","user":"subject"}}"#,
false,
).await.unwrap();
		assert_eq!(denied.status(), StatusCode::PRECONDITION_FAILED);
		let id = denied.headers()["x-agentgateway-audit-id"]
			.to_str()
			.unwrap();
		let denied = send("POST", "/api/config/raw", "prompt-marker", false)
			.await
			.unwrap();
		assert_eq!(denied.status(), StatusCode::FORBIDDEN);
		assert_eq!(
			send("GET", "/api/audit", "", false).await.unwrap().status(),
			StatusCode::FORBIDDEN
		);
		assert_eq!(
			send("GET", "/api/audit/export", "", true)
				.await
				.unwrap()
				.status(),
			StatusCode::FORBIDDEN
		);
		let response = send(
			"GET",
			"/api/audit?actor=subject&organization=org&workspace=space",
			"",
			true,
		)
		.await
		.unwrap();
		assert_eq!(response.status(), StatusCode::OK);
		let bytes = axum::body::to_bytes(response.into_body(), 100000)
			.await
			.unwrap();
		let data: Value = serde_json::from_slice(&bytes).unwrap();
		assert_eq!(data["events"].as_array().unwrap().len(), 1);
		assert_eq!(data["events"][0]["requestId"], id);
		assert_eq!(data["events"][0]["action"], "issueKey");
		let response = send("GET", "/api/audit", "", true).await.unwrap();
		let bytes = axum::body::to_bytes(response.into_body(), 100000)
			.await
			.unwrap();
		let data: Value = serde_json::from_slice(&bytes).unwrap();
		assert_eq!(data["events"].as_array().unwrap().len(), 4);
		assert!(!data.to_string().contains("marker"));
		let raw = data["events"]
			.as_array()
			.unwrap()
			.iter()
			.find(|e| e["resource"] == "/api/config/raw")
			.unwrap();
		assert!(raw["generation"].is_null());
	}

	#[tokio::test]
	async fn config_resource_api_does_not_require_client_generations() {
		let dir = tempfile::tempdir().unwrap();
		let path = dir.path().join("config.yaml");
		fs_err::write(&path, "{}").unwrap();
		let mut app = test_app(false);
		let state = Arc::get_mut(&mut app.state).unwrap();
		state.storage.mode = ConfigStoreMode::Hybrid;
		state.xds.local_config = Some(ConfigSource::File(path));
		app.config_resource_store = Some(
			crate::config_store::setup(&crate::database::DatabaseConfig {
				url: format!("sqlite://{}", dir.path().join("config.db").display()),
				max_connections: None,
			})
			.await
			.unwrap(),
		);
		let router = router(
			app.state.clone(),
			app.model_catalog.clone(),
			app.config_resource_store.clone(),
			app.resource_manager.clone(),
			&EMPTY_ASSETS_DIR,
		);
		let mut uid = None;
		for (method, uri, body) in [
			(
				"PUT",
				"/api/config/resources/modelCatalog",
				r#"{"resources":[{"value":{"custom":{}}}]}"#,
			),
			(
				"PUT",
				"/api/config/resources/modelCatalog/default?waitForReload=true",
				r#"{"value":{"custom":{}}}"#,
			),
			("GET", "/api/config/resources", ""),
			("GET", "/api/config/resources/modelCatalog", ""),
			("DELETE", "/api/config/resources/modelCatalog/default", ""),
		] {
			let response = router
				.clone()
				.oneshot(
					axum::extract::Request::builder()
						.method(method)
						.uri(uri)
						.header("content-type", "application/json")
						.body(axum::body::Body::from(body))
						.unwrap(),
				)
				.await
				.unwrap();
			let status = response.status();
			let body = axum::body::to_bytes(response.into_body(), usize::MAX)
				.await
				.unwrap();
			assert_eq!(status, StatusCode::OK, "{method} {uri}: {body:?}");
			let value: Value = serde_json::from_slice(&body).unwrap();
			assert!(value.get("generation").is_none(), "{method} {uri}: {value}");
			if method != "DELETE" {
				let returned_uid =
					uuid::Uuid::parse_str(value["resources"][0]["uid"].as_str().unwrap()).unwrap();
				assert_eq!(returned_uid, *uid.get_or_insert(returned_uid));
			}
		}
	}

	#[tokio::test]
	async fn budget_resources_round_trip_in_file_and_hybrid() {
		const COLLECTION: &str = "/api/config/resources/llm.budget";
		const ITEM: &str = "/api/config/resources/llm.budget/team";
		for mode in [ConfigStoreMode::File, ConfigStoreMode::Hybrid] {
			let dir = tempfile::tempdir().unwrap();
			let path = dir.path().join("config.yaml");
			let db = crate::database::DatabaseConfig {
				url: format!("sqlite://{}", dir.path().join("config.db").display()),
				max_connections: None,
			};
			let config = serde_json::json!({
			 "config":{"database":{"url":db.url},"standardAttributes":{"costCenter":"jwt.team"}},
			 "llm":{"models":[{"name":"mini","provider":"openAI","params":{"model":"mini","apiKey":"fixture"}}],
				"budgets":[{"name":"baseline","limit":{"unit":"Tokens","amount":42},"onBudgetExceeded":"Audit"}]}
			});
			let base = yaml::to_string(&config).unwrap();
			fs_err::write(&path, &base).unwrap();
			let mut app = test_app(false);
			if mode == ConfigStoreMode::Hybrid {
				app.config_resource_store = Some(crate::config_store::setup(&db).await.unwrap());
			}
			let state = Arc::get_mut(&mut app.state).unwrap();
			state.storage.mode = mode;
			state.database = Some(db);
			state.xds.local_config = Some(ConfigSource::File(path.clone()));
			assert!(app.budget_writes());
			Arc::get_mut(&mut app.state).unwrap().storage.ui_read_only = true;
			assert!(!app.budget_writes());
			let state = Arc::get_mut(&mut app.state).unwrap();
			state.storage.ui_read_only = false;
			state.fleet = Some(Default::default());
			assert!(!app.budget_writes());
			Arc::get_mut(&mut app.state).unwrap().fleet = None;
			let router = router(
				app.state,
				app.model_catalog,
				app.config_resource_store,
				app.resource_manager,
				&EMPTY_ASSETS_DIR,
			);
			let send = async |method: &str, uri: &str, version: Option<&str>, body: Value| {
				let mut req = axum::extract::Request::builder()
					.method(method)
					.uri(uri)
					.header("content-type", "application/json");
				if let Some(v) = version {
					req = req.header(
						if v == "*" {
							"if-none-match"
						} else {
							"if-match"
						},
						v,
					);
				}
				let response = router
					.clone()
					.oneshot(req.body(axum::body::Body::from(body.to_string())).unwrap())
					.await
					.unwrap();
				let status = response.status();
				let data = axum::body::to_bytes(response.into_body(), usize::MAX)
					.await
					.unwrap();
				(
					status,
					serde_json::from_slice::<Value>(&data)
						.unwrap_or_else(|_| Value::String(String::from_utf8_lossy(&data).into_owned())),
				)
			};
			let mut entry = serde_json::json!({"name":"team","subject":{"costCenter":"*"},"limit":{"unit":"USD","amount":0.123456789},"onBudgetExceeded":"Block","onUnresolvedSubject":"Block"});
			let create = serde_json::json!({"resources":[{"value":entry}]});
			for (unit, amount) in [
				("Tokens", "1000000000000000000.1"),
				("Tokens", "9007199254740993.0"),
				("Tokens", "9007199254740993e0"),
				("USD", "1000000000.000000001"),
			] {
				let raw = create
					.to_string()
					.replace("0.123456789", amount)
					.replace("USD", unit);
				let req = axum::extract::Request::builder()
					.method("PUT")
					.uri(COLLECTION)
					.header("content-type", "application/json")
					.body(axum::body::Body::from(raw))
					.unwrap();
				assert_eq!(
					router.clone().oneshot(req).await.unwrap().status(),
					StatusCode::UNPROCESSABLE_ENTITY
				);
			}
			let ((a, first), (b, second)) = tokio::join!(
				send("PUT", COLLECTION, Some("*"), create.clone()),
				send("PUT", COLLECTION, Some("*"), create)
			);
			let mut results = [a, b];
			results.sort();
			assert_eq!(
				results,
				[StatusCode::OK, StatusCode::CONFLICT],
				"{first} {second}"
			);
			let list = async || {
				let (status, result) = send("GET", COLLECTION, None, Value::Null).await;
				assert_eq!(status, StatusCode::OK, "{result}");
				result["resources"].as_array().unwrap().clone()
			};
			let rows = list().await;
			assert_eq!(rows.len(), 2);
			assert_eq!(
				rows.iter().find(|r| r["id"] == "team").unwrap()["value"],
				entry
			);
			let (status, data) = send("GET", "/api/config/dimensions", None, Value::Null).await;
			assert_eq!(status, StatusCode::OK, "{data}");
			let mut changed = data["value"].clone();
			changed["attributes"] = serde_json::json!([]);
			for uri in [
				"/api/config/dimensions?dryRun=All",
				"/api/config/dimensions",
			] {
				let (status, result) = send(
					"PUT",
					uri,
					data["resourceVersion"].as_str(),
					changed.clone(),
				)
				.await;
				assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{result}");
			}
			entry["limit"]["amount"] = 1.into();
			let tag = rows.iter().find(|r| r["id"] == "team").unwrap()["resourceVersion"]
				.as_str()
				.unwrap();
			let (status, result) = send("PUT", ITEM, Some(tag), serde_json::json!({"value":entry})).await;
			assert_eq!(status, StatusCode::OK, "{result}");
			for method in ["PUT", "DELETE"] {
				assert_eq!(
					send(method, ITEM, Some(tag), serde_json::json!({"value":entry}))
						.await
						.0,
					StatusCode::PRECONDITION_FAILED
				);
			}
			if mode == ConfigStoreMode::Hybrid {
				assert_eq!(
					send("DELETE", ITEM, Some("1"), Value::Null).await.0,
					StatusCode::PRECONDITION_FAILED
				);
				assert_eq!(fs_err::read_to_string(&path).unwrap(), base);
			}
			entry["subject"] = serde_json::json!({"unknown":"*"});
			assert!(
				!send("PUT", ITEM, Some("2"), serde_json::json!({"value":entry}))
					.await
					.0
					.is_success()
			);
			assert_eq!(
				list().await.iter().find(|r| r["id"] == "team").unwrap()["value"]["limit"]["amount"],
				1
			);
			assert_eq!(
				send("DELETE", ITEM, Some("2"), Value::Null).await.0,
				StatusCode::OK
			);
			if mode == ConfigStoreMode::Hybrid {
				let new = serde_json::json!({"resources":[{"value":{"name":"team","limit":{"unit":"Tokens","amount":1},"onBudgetExceeded":"Audit"}}]});
				assert_eq!(
					send("PUT", COLLECTION, Some("*"), new).await.0,
					StatusCode::OK
				);
				assert_eq!(
					send("DELETE", ITEM, Some(tag), Value::Null).await.0,
					StatusCode::PRECONDITION_FAILED
				);
				let current = list().await;
				let version = current.iter().find(|r| r["id"] == "team").unwrap()["resourceVersion"]
					.as_str()
					.unwrap();
				assert_eq!(
					send("DELETE", ITEM, Some(version), Value::Null).await.0,
					StatusCode::OK
				);
			}
			let rows = list().await;
			assert_eq!(rows.len(), 1);
			assert_eq!(rows[0]["id"], "baseline");
			let exact = "1000000000.000000001";
			let original = fs_err::read_to_string(&path).unwrap();
			fs_err::write(
				&path,
				original
					.replace("Tokens", "USD")
					.replace("amount: 42", &format!("amount: {exact}")),
			)
			.unwrap();
			let req = axum::extract::Request::builder()
				.uri(COLLECTION)
				.body(axum::body::Body::empty())
				.unwrap();
			let response = router.clone().oneshot(req).await.unwrap();
			assert_eq!(response.status(), StatusCode::OK);
			let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
				.await
				.unwrap();
			let body = std::str::from_utf8(&bytes).unwrap();
			assert!(body.contains(&format!("\"amount\":{exact}")), "{body}");
		}
	}

	// Two admins open the same resource; the second save must not silently overwrite the first.
	#[tokio::test]
	async fn if_match_rejects_stale_item_writes() {
		let dir = tempfile::tempdir().unwrap();
		let path = dir.path().join("config.yaml");
		fs_err::write(&path, "{}").unwrap();
		let mut app = test_app(false);
		let state = Arc::get_mut(&mut app.state).unwrap();
		state.storage.mode = ConfigStoreMode::Hybrid;
		state.xds.local_config = Some(ConfigSource::File(path));
		app.config_resource_store = Some(
			crate::config_store::setup(&crate::database::DatabaseConfig {
				url: format!("sqlite://{}", dir.path().join("config.db").display()),
				max_connections: None,
			})
			.await
			.unwrap(),
		);
		let router = router(
			app.state.clone(),
			app.model_catalog.clone(),
			app.config_resource_store.clone(),
			app.resource_manager.clone(),
			&EMPTY_ASSETS_DIR,
		);
		let send = async |method: &str, uri: &str, if_match: Option<&str>, body: &'static str| {
			let mut request = axum::extract::Request::builder()
				.method(method)
				.uri(uri)
				.header("content-type", "application/json");
			if let Some(if_match) = if_match {
				request = request.header("if-match", if_match);
			}
			router
				.clone()
				.oneshot(request.body(axum::body::Body::from(body)).unwrap())
				.await
				.unwrap()
				.status()
		};
		let item = "/api/config/resources/modelCatalog/default";
		let value = r#"{"value":{"custom":{}}}"#;
		assert_eq!(
			send(
				"PUT",
				"/api/config/resources/modelCatalog",
				None,
				r#"{"resources":[{"value":{"custom":{}}}]}"#
			)
			.await,
			StatusCode::OK
		);
		for (if_match, status) in [
			("2", StatusCode::PRECONDITION_FAILED),
			("1", StatusCode::OK),
			("\"1\"", StatusCode::OK),
			("W/\"1\"", StatusCode::OK),
			("*", StatusCode::OK),
			("nope", StatusCode::BAD_REQUEST),
		] {
			assert_eq!(
				send("PUT", item, Some(if_match), value).await,
				status,
				"PUT with If-Match {if_match}"
			);
		}
		assert_eq!(
			send("DELETE", item, Some("2"), "").await,
			StatusCode::PRECONDITION_FAILED
		);
		assert_eq!(send("DELETE", item, Some("1"), "").await, StatusCode::OK);

		let policy = "/api/config/resources/llm.policy/apiKey";
		let value = r#"{"value":{"mode":"optional"}}"#;
		assert_eq!(send("PUT", policy, None, value).await, StatusCode::OK);
		assert_eq!(send("DELETE", policy, Some("1"), "").await, StatusCode::OK);
		assert_eq!(
			send("PUT", policy, Some("1"), value).await,
			StatusCode::PRECONDITION_FAILED
		);
	}

	#[tokio::test]
	async fn if_none_match_rejects_existing_collection_writes() {
		let dir = tempfile::tempdir().unwrap();
		let path = dir.path().join("config.yaml");
		fs_err::write(&path, "{}").unwrap();
		let mut app = test_app(false);
		Arc::get_mut(&mut app.state).unwrap().xds.local_config = Some(ConfigSource::File(path));
		let router = router(
			app.state.clone(),
			app.model_catalog.clone(),
			app.config_resource_store.clone(),
			app.resource_manager.clone(),
			&EMPTY_ASSETS_DIR,
		);
		let create = async || {
			let request = axum::extract::Request::builder()
				.method("PUT")
				.uri("/api/config/resources/llm.model")
				.header("content-type", "application/json")
				.header("if-none-match", "*")
				.body(axum::body::Body::from(
					r#"{"resources":[{"value":{"name":"openai/*","provider":"openai"}}]}"#,
				))
				.unwrap();
			router.clone().oneshot(request).await.unwrap().status()
		};
		assert_eq!(create().await, StatusCode::OK);
		assert_eq!(create().await, StatusCode::CONFLICT);
	}

	#[tokio::test]
	async fn cel_playground_sample_context_evaluates() {
		let data: Value =
			serde_json::from_str(include_str!("../../../ui/src/pages/celSampleContext.json")).unwrap();
		let resp = handle_cel(Json(CelRequest {
			expression: "1 + 2".to_string(),
			data: Some(data),
		}))
		.await;
		let status = resp.status();
		let body = axum::body::to_bytes(resp.into_body(), usize::MAX)
			.await
			.unwrap();
		assert_eq!(status, StatusCode::OK, "{}", String::from_utf8_lossy(&body));
		let body: Value = serde_json::from_slice(&body).unwrap();
		assert_eq!(body, serde_json::json!({"result": 3, "error": null}));
	}

	#[tokio::test]
	async fn session_keys_are_never_exposed() {
		let dir = tempfile::tempdir().unwrap();
		let path = dir.path().join("config.yaml");
		fs_err::write(&path, "{}").unwrap();
		let mut app = test_app(false);
		let state = Arc::get_mut(&mut app.state).unwrap();
		state.storage.mode = ConfigStoreMode::Hybrid;
		state.xds.local_config = Some(ConfigSource::File(path.clone()));
		let store = crate::config_store::setup(&crate::database::DatabaseConfig {
			url: format!("sqlite://{}", dir.path().join("config.db").display()),
			max_connections: None,
		})
		.await
		.unwrap();
		let db_key = store.session_key().await.unwrap();
		app.config_resource_store = Some(store);
		let router = router(
			app.state.clone(),
			app.model_catalog.clone(),
			app.config_resource_store.clone(),
			app.resource_manager.clone(),
			&EMPTY_ASSETS_DIR,
		);
		for (method, uri, body, want) in [
			("GET", "/api/config/resources", "", StatusCode::OK),
			(
				"GET",
				"/api/config/resources/session.key",
				"",
				StatusCode::BAD_REQUEST,
			),
			(
				"PUT",
				"/api/config/resources/session.key/default",
				r#"{"value":{"key":"x"}}"#,
				StatusCode::BAD_REQUEST,
			),
			(
				"DELETE",
				"/api/config/resources/session.key/default",
				"",
				StatusCode::BAD_REQUEST,
			),
		] {
			let response = router
				.clone()
				.oneshot(
					axum::extract::Request::builder()
						.method(method)
						.uri(uri)
						.header("content-type", "application/json")
						.body(axum::body::Body::from(body))
						.unwrap(),
				)
				.await
				.unwrap();
			let status = response.status();
			let body = axum::body::to_bytes(response.into_body(), usize::MAX)
				.await
				.unwrap();
			let body = String::from_utf8_lossy(&body);
			assert_eq!(status, want, "{method} {uri}: {body}");
			assert!(!body.contains(&db_key), "{method} {uri}: {body}");
		}
		assert_eq!(
			app
				.config_resource_store
				.unwrap()
				.session_key()
				.await
				.unwrap(),
			db_key
		);
	}

	#[tokio::test]
	async fn config_writes_preserve_yaml_comments_and_validate_before_writing() {
		let dir = tempfile::tempdir().unwrap();
		let path = dir.path().join("config.yaml");
		let mut app = test_app(false);
		Arc::get_mut(&mut app.state).unwrap().xds.local_config = Some(ConfigSource::File(path.clone()));

		for header in ["", "# yaml-language-server: $schema=./custom-schema.json\n"] {
			let original = format!(
				"{header}# My gateway\nbinds:\n- port: 8080\n  listeners: []\n\n# Keep this section\nconfig: {{}} # global settings\n"
			);
			fs_err::write(&path, &original).unwrap();
			let mut updated: Value = yaml::from_str(&original).unwrap();
			updated["binds"][0]["port"] = serde_json::json!(9090);
			let _ = write_config(State(app.clone()), Json(updated.clone()))
				.await
				.unwrap();
			let written = fs_err::read_to_string(&path).unwrap();
			let expected = original.replace("port: 8080", "port: 9090");
			let expected = if header.is_empty() {
				format!("{CONFIG_SCHEMA_HEADER}{expected}")
			} else {
				expected
			};
			assert_eq!(written, expected);
			assert_eq!(yaml::from_str::<Value>(&written).unwrap(), updated);

			let _ = write_config(State(app.clone()), Json(updated.clone()))
				.await
				.unwrap();
			assert_eq!(fs_err::read_to_string(&path).unwrap(), written);

			updated["binds"][0]["port"] = serde_json::json!("invalid");
			assert!(
				write_config(State(app.clone()), Json(updated))
					.await
					.is_err()
			);
			assert_eq!(fs_err::read_to_string(&path).unwrap(), written);
		}
	}

	#[tokio::test]
	async fn hybrid_file_writes_cannot_change_traffic_roles() {
		let dir = tempfile::tempdir().unwrap();
		let path = dir.path().join("config.yaml");
		let mut app = test_app(false);
		let cfg = Arc::get_mut(&mut app.state).unwrap();
		cfg.xds.local_config = Some(ConfigSource::File(path.clone()));
		cfg.storage.mode = ConfigStoreMode::Hybrid;
		let original = "roleBindings: [{roles: [ops], subjects: [{user: alice}]}]";
		fs_err::write(&path, "{}").unwrap();
		let templated = original.replace("roleBindings", "${AGW_MISSING_ROLE_FIELD:-roleBindings}");
		assert!(matches!(
			write_raw_config(State(app.clone()), yaml_headers(), templated).await,
			Err(ErrorResponse::Status(StatusCode::FORBIDDEN, _))
		));
		fs_err::write(&path, original).unwrap();
		assert!(
			write_config(State(app.clone()), Json(serde_json::json!({})))
				.await
				.is_err()
		);
		assert!(
			write_raw_config(
				State(app.clone()),
				yaml_headers(),
				original.replace("alice", "other")
			)
			.await
			.is_err()
		);
		assert_eq!(fs_err::read_to_string(&path).unwrap(), original);
		let _ = write_raw_config(State(app), yaml_headers(), format!("{original}\nbinds: []"))
			.await
			.unwrap();
	}

	#[tokio::test]
	async fn raw_config_round_trips_file_text_and_validates_before_writing() {
		let dir = tempfile::tempdir().unwrap();
		let path = dir.path().join("config.yaml");
		let mut app = test_app(false);
		Arc::get_mut(&mut app.state).unwrap().xds.local_config = Some(ConfigSource::File(path.clone()));

		let original = "# yaml-language-server: $schema=./custom-schema.json\n# My gateway\nbinds:\n- port: 8080 # inline\n  listeners: []\n";
		fs_err::write(&path, original).unwrap();
		assert_eq!(get_raw_config(State(app.clone())).await.unwrap(), original);

		// A comment-only change is written byte for byte.
		let commented = format!("{original}# typed in the raw editor\n");
		let _ = write_raw_config(State(app.clone()), yaml_headers(), commented.clone())
			.await
			.unwrap();
		assert_eq!(fs_err::read_to_string(&path).unwrap(), commented);

		// Line endings are kept as well.
		let crlf = commented.replace('\n', "\r\n");
		let _ = write_raw_config(State(app.clone()), yaml_headers(), crlf.clone())
			.await
			.unwrap();
		assert_eq!(fs_err::read_to_string(&path).unwrap(), crlf);
		assert_eq!(get_raw_config(State(app.clone())).await.unwrap(), crlf);

		// The written text is not rewritten: no schema header is added and formatting is kept.
		let unformatted = "binds:\n-   port: 9090\n    listeners: []\n";
		let _ = write_raw_config(State(app.clone()), yaml_headers(), unformatted.to_string())
			.await
			.unwrap();
		assert_eq!(fs_err::read_to_string(&path).unwrap(), unformatted);

		// Invalid configuration is rejected without touching the file.
		for invalid in ["binds:\n- port: invalid\n", "binds: [\n"] {
			assert!(
				write_raw_config(State(app.clone()), yaml_headers(), invalid.to_string())
					.await
					.is_err()
			);
			assert_eq!(fs_err::read_to_string(&path).unwrap(), unformatted);
		}

		let read_only = test_app(true);
		assert!(
			write_raw_config(State(read_only), yaml_headers(), unformatted.to_string())
				.await
				.is_err()
		);
	}

	#[tokio::test]
	async fn raw_config_write_rejects_cross_origin_simple_request_content_types() {
		let dir = tempfile::tempdir().unwrap();
		let path = dir.path().join("config.yaml");
		let original = "binds:\n- port: 8080\n  listeners: []\n";
		fs_err::write(&path, original).unwrap();
		let mut app = test_app(false);
		Arc::get_mut(&mut app.state).unwrap().xds.local_config = Some(ConfigSource::File(path.clone()));
		let router = router(
			app.state.clone(),
			app.model_catalog.clone(),
			app.config_resource_store.clone(),
			app.resource_manager.clone(),
			&EMPTY_ASSETS_DIR,
		);
		let post = |content_type: Option<&str>, body: &str| {
			let mut request = axum::extract::Request::builder()
				.method("POST")
				.uri("/api/config/raw")
				.header("origin", "https://attacker.example");
			if let Some(content_type) = content_type {
				request = request.header("content-type", content_type);
			}
			router.clone().oneshot(
				request
					.body(axum::body::Body::from(body.to_string()))
					.unwrap(),
			)
		};

		// CORS-safelisted content types must not reach the file.
		let rewritten = "binds:\n- port: 9090\n  listeners: []\n";
		for content_type in [
			None,
			Some("text/plain"),
			Some("text/plain;charset=UTF-8"),
			Some("application/x-www-form-urlencoded"),
			Some("multipart/form-data"),
		] {
			let response = post(content_type, rewritten).await.unwrap();
			assert_eq!(
				response.status(),
				StatusCode::UNSUPPORTED_MEDIA_TYPE,
				"{content_type:?}"
			);
			assert_eq!(fs_err::read_to_string(&path).unwrap(), original);
		}

		for content_type in ["application/yaml", "Application/YAML; charset=utf-8"] {
			fs_err::write(&path, original).unwrap();
			let response = post(Some(content_type), rewritten).await.unwrap();
			assert_eq!(response.status(), StatusCode::OK, "{content_type}");
			assert_eq!(fs_err::read_to_string(&path).unwrap(), rewritten);
		}
	}

	fn yaml_headers() -> HeaderMap {
		let mut headers = HeaderMap::new();
		headers.insert(
			http::header::CONTENT_TYPE,
			RAW_CONFIG_CONTENT_TYPE.parse().unwrap(),
		);
		headers
	}

	#[tokio::test]
	async fn runtime_user_uses_standard_attributes_without_log_storage() {
		let app = test_app(false);
		assert!(app.state.logging.database.is_none());
		for (expression, jwt, expected_subject, can_logout) in [
			(None, true, Some("user@example.com"), false),
			(None, true, Some("user@example.com"), true),
			(None, false, Some("basic-user"), false),
			(
				Some("request.headers['x-display-user']"),
				true,
				Some("custom-user"),
				false,
			),
			(Some("null"), true, None, false),
			(Some("null"), true, Some("jwt-user"), true),
			(
				Some("request.headers['missing']"),
				true,
				Some("jwt-user"),
				true,
			),
			(Some("42"), true, None, false),
			(Some("request.headers['missing']"), true, None, false),
		] {
			// Reuse the app to verify updates replace the mapping used by the handler.
			app.state.logging.standard_attributes.store(Arc::new(
				crate::config::standard_attributes(Some(&crate::RawStandardAttributes {
					custom: Default::default(),
					user: expression.map(str::to_owned),
					group: None,
					session: None,
				}))
				.unwrap(),
			));
			let mut req = axum::extract::Request::builder()
				.uri("http://localhost/api/runtime")
				.header("x-display-user", "custom-user")
				.body(axum::body::Body::empty())
				.unwrap();
			if jwt {
				req.extensions_mut().insert(crate::http::jwt::Claims {
					inner: serde_json::json!({"sub": "jwt-user", "name": "Display Name", "email": "user@example.com"}).as_object().unwrap().clone(),
					..Default::default()
				});
			} else {
				req.extensions_mut().insert(crate::http::basicauth::Claims {
					username: "basic-user".into(),
				});
			}
			if can_logout {
				req
					.extensions_mut()
					.insert(crate::http::oidc::AuthenticatedSession {
						login_iat: None,
						can_logout,
					});
			}
			let response = get_runtime(State(app.clone()), req).await.into_response();
			assert_eq!(response.headers()["cache-control"], "no-store");
			let body = axum::body::to_bytes(response.into_body(), usize::MAX)
				.await
				.unwrap();
			let runtime: Value = serde_json::from_slice(&body).unwrap();
			assert_eq!(runtime["ui"]["features"]["telemetry"], false);
			let expected = expected_subject
				.map(|subject| {
					serde_json::json!({
						"subject": subject,
						"canLogout": can_logout,
						"name": if jwt { Some("Display Name") } else { None },
						"email": if jwt { Some("user@example.com") } else { None },
					})
				})
				.unwrap_or(Value::Null);
			assert_eq!(runtime["user"], expected, "expression: {expression:?}");
		}
	}

	#[tokio::test]
	async fn ensure_writable_blocks_when_read_only() {
		let app = test_app(true);
		let response = app
			.ensure_writable()
			.expect_err("should be forbidden")
			.into_response();
		assert_eq!(response.status(), StatusCode::FORBIDDEN);
	}

	#[tokio::test]
	async fn hybrid_file_lock_allows_only_resource_writes() {
		let mut app = test_app(false);
		let storage = &mut Arc::get_mut(&mut app.state).unwrap().storage;
		storage.mode = ConfigStoreMode::Hybrid;
		storage.file_read_only = true;
		assert!(app.ensure_writable().is_ok());
		assert_eq!(
			app
				.ensure_file_writable()
				.unwrap_err()
				.into_response()
				.status(),
			StatusCode::FORBIDDEN
		);
		Arc::get_mut(&mut app.state).unwrap().storage.ui_read_only = true;
		assert_eq!(
			app.ensure_writable().unwrap_err().into_response().status(),
			StatusCode::FORBIDDEN
		);
	}

	#[tokio::test]
	async fn ensure_writable_allows_when_not_read_only() {
		let app = test_app(false);
		assert!(app.ensure_writable().is_ok());
	}

	static TEST_UI_ASSETS: Dir<'static> = Dir::new(
		"",
		&[
			include_dir::DirEntry::File(include_dir::File::new(
				"index.html",
				b"<!doctype html><html><head><script src=\"./assets/index.js\"></script></head></html>",
			)),
			include_dir::DirEntry::Dir(Dir::new(
				"assets",
				&[include_dir::DirEntry::File(include_dir::File::new(
					"assets/index.js",
					b"console.log(1)",
				))],
			)),
		],
	);

	#[tokio::test]
	async fn rbac_keeps_login_assets_public_and_management_data_private() {
		let mut app = test_app(true);
		Arc::get_mut(&mut app.state).unwrap().rbac = Some(crate::rbac::ManagementRbac {
			issuer: "issuer".into(),
			admins: vec![],
			policies: vec![],
		});
		let router = router(
			app.state,
			app.model_catalog,
			None,
			app.resource_manager,
			&TEST_UI_ASSETS,
		);
		for (uri, expected) in [
			("/ui/login", StatusCode::OK),
			("/ui/assets/index.js", StatusCode::OK),
			("/api/runtime", StatusCode::FORBIDDEN),
			("/api/config/access", StatusCode::FORBIDDEN),
			("/api/config/raw", StatusCode::FORBIDDEN),
		] {
			let response = router
				.clone()
				.oneshot(
					axum::extract::Request::builder()
						.uri(uri)
						.body(axum::body::Body::empty())
						.unwrap(),
				)
				.await
				.unwrap();
			assert_eq!(response.status(), expected, "{uri}");
		}
	}

	#[tokio::test]
	async fn ui_is_served_under_the_configured_base_path() {
		for base_path in ["", "/team/agentgateway"] {
			let app = test_app(true);
			let router = router(
				app.state.clone(),
				app.model_catalog.clone(),
				None,
				app.resource_manager.clone(),
				&TEST_UI_ASSETS,
			);
			let get = |uri: &'static str| {
				let router = router.clone();
				async move {
					let response = router
						.oneshot(
							axum::extract::Request::builder()
								.uri(uri)
								.extension(UiBasePath(agent_core::strng::new(base_path)))
								.body(axum::body::Body::empty())
								.unwrap(),
						)
						.await
						.unwrap();
					let status = response.status();
					let location = response
						.headers()
						.get(http::header::LOCATION)
						.map(|v| v.to_str().unwrap().to_string());
					let body = axum::body::to_bytes(response.into_body(), usize::MAX)
						.await
						.unwrap();
					(status, location, String::from_utf8(body.to_vec()).unwrap())
				}
			};

			let (status, location, _) = get("/").await;
			assert_eq!(status, StatusCode::PERMANENT_REDIRECT);
			assert_eq!(location, Some(format!("{base_path}/ui/")));
			let (status, location, _) = get("/api/auth/login").await;
			assert_eq!(status, StatusCode::SEE_OTHER);
			assert_eq!(location, Some(format!("{base_path}/ui")));
			for uri in ["/ui", "/ui/", "/ui/llm/models", "/ui/settings/ui?tab=1"] {
				let (status, _, body) = get(uri).await;
				assert_eq!(status, StatusCode::OK, "{uri}");
				assert!(
					body.starts_with(&format!(
						"<!doctype html><html><head><base href=\"{base_path}/ui/\"><script"
					)),
					"{uri}: {body}"
				);
			}
			let (status, _, body) = get("/ui/assets/index.js").await;
			assert_eq!(status, StatusCode::OK);
			assert_eq!(body, "console.log(1)");
		}
	}

	#[test]
	fn ui_base_path_is_validated() {
		for input in ["", "/agw", "/team/agw"] {
			assert!(validate_ui_base_path(input).is_ok(), "{input}");
		}
		for input in ["/", "/agw/", "agw", "//agw", "/a\"b", "/a?x=1", "/a b"] {
			assert!(validate_ui_base_path(input).is_err(), "{input}");
		}
	}
}
