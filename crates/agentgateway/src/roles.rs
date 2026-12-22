//! Data plane role bindings. A policy retains the bindings of its
//! validated snapshot, including while a replacement is being prepared.
use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;

use ::cel::{FunctionContext, ResolveResult, Value, objects::ListValue};
use anyhow::{Context, ensure};
use serde::Deserialize;

use crate::cel::{Attributes, Executor, Expression};
use crate::rbac::valid;
use crate::types::proto::agent::{
	TrafficRoleBindings,
	traffic_role_bindings::{Binding, Subject, Values},
};

#[derive(Debug, Clone, Deserialize)]
#[serde(deny_unknown_fields)]
#[cfg_attr(feature = "schema", derive(schemars::JsonSchema))]
pub(crate) struct RoleBinding {
	/// Traffic roles granted to a caller matching any one subject.
	roles: Vec<String>,
	/// All standard attributes in a single subject must match.
	subjects: Vec<BTreeMap<String, String>>,
}

#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct File {
	#[serde(default)]
	role_bindings: Vec<RoleBinding>,
	config: Option<Settings>,
}

#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Settings {
	standard_attributes: Option<crate::RawStandardAttributes>,
}

#[derive(Debug, Default)]
pub(crate) struct Bindings {
	attributes: BTreeMap<String, Expression>,
	grants: Vec<Binding>,
}

tokio::task_local! {
		// Local policies can be decoded both by serde and during async conversion.
		static PARSING: Arc<Bindings>;
}

pub(crate) async fn with_file<T>(
	s: &str,
	build: impl Future<Output = anyhow::Result<T>>,
) -> anyhow::Result<T> {
	let bindings = Bindings::parse(s)?;
	PARSING.scope(Arc::new(bindings), build).await
}

pub(crate) fn current() -> Option<Arc<Bindings>> {
	PARSING
		.try_with(Arc::clone)
		.ok()
		.filter(|b| !b.grants.is_empty())
}

// A request can be indexed as well as selected. Reject raw/dynamically
// indexed request objects so the body cannot be reached through an alias.
pub(crate) fn early_attribute(expr: &::cel::IdedExpr) -> bool {
	use ::cel::common::ast::{Expr, operators};
	let mut requests = 0;
	let mut safe = 0;
	let mut valid = true;
	let is_request = |e: &Expr| matches!(e,Expr::Ident(id) if id=="request");
	let early = |key: &str| !matches!(key, "body" | "bodyPrefix");
	expr.walk(&mut |node| match &node.expr {
		Expr::Ident(id) if id == "request" => requests += 1,
		Expr::Ident(id) if matches!(id.as_str(), "mcp" | "llm" | "llmRequest" | "response") => {
			valid = false
		},
		Expr::Select(s) if is_request(&s.operand.expr) && early(&s.field) => safe += 1,
		Expr::Call(c)
			if matches!(
				c.func_name.as_str(),
				operators::INDEX | operators::OPT_INDEX
			) && c.args.len() == 2
				&& is_request(&c.args[0].expr)
				&& matches!(&c.args[1].expr,Expr::Inline(Value::String(key)) if early(key)) =>
		{
			safe += 1
		},
		Expr::Call(c) if matches!(c.func_name.as_str(), "has_role" | "variables") => valid = false,
		_ => {},
	});
	valid && requests == safe
}

impl Bindings {
	fn parse(s: &str) -> anyhow::Result<Self> {
		let file: File = crate::serdes::yaml::from_str(s)?;
		let attrs = file
			.config
			.and_then(|s| s.standard_attributes)
			.unwrap_or_default();
		let mut fields = attrs.custom;
		fields.insert(
			"user".into(),
			attrs
				.user
				.unwrap_or_else(|| crate::config::DEFAULT_UI_USER_ATTRIBUTE.into()),
		);
		fields.insert(
			"group".into(),
			attrs
				.group
				.unwrap_or_else(|| crate::config::DEFAULT_UI_GROUP_ATTRIBUTE.into()),
		);
		let bindings = file
			.role_bindings
			.into_iter()
			.map(|binding| {
				let subjects = binding
					.subjects
					.into_iter()
					.map(|subject| {
						let mut dimensions = std::collections::HashMap::new();
						for (id, value) in subject {
							ensure!(valid(&value), "invalid value for {id}");
							dimensions.insert(
								id,
								Values {
									values: vec![value],
								},
							);
						}
						Ok(Subject { dimensions })
					})
					.collect::<anyhow::Result<_>>()?;
				Ok(Binding {
					roles: binding.roles,
					subjects,
				})
			})
			.collect::<anyhow::Result<_>>()?;
		Self::compile(TrafficRoleBindings {
			expressions: fields.into_iter().collect(),
			bindings,
		})
	}

	pub(crate) fn compile(snapshot: TrafficRoleBindings) -> anyhow::Result<Self> {
		let mut attributes = BTreeMap::new();
		for (index, b) in snapshot.bindings.iter().enumerate() {
			ensure!(
				!b.roles.is_empty() && b.roles.iter().all(|r| valid(r)) && !b.subjects.is_empty(),
				"roleBindings[{index}]: expected roles and subjects"
			);
			for subject in &b.subjects {
				ensure!(
					!subject.dimensions.is_empty(),
					"roleBindings[{index}]: empty subject"
				);
				for (name, values) in &subject.dimensions {
					ensure!(
						!values.values.is_empty() && values.values.iter().all(|v| !v.is_empty()),
						"roleBindings[{index}]: missing values for {name}"
					);
					if attributes.contains_key(name) {
						continue;
					}
					let source = snapshot.expressions.get(name).with_context(|| {
						format!("roleBindings[{index}]: subject references unknown standard attribute {name:?}")
					})?;
					let expression = Expression::new_strict(source)?;
					let flags = expression.attributes();
					ensure!(
						![
							Attributes::Llm,
							Attributes::LlmRequest,
							Attributes::Mcp,
							Attributes::RequestBody,
							Attributes::Response
						]
						.iter()
						.any(|a| flags.contains(*a))
							&& early_attribute(expression.ast())
							&& crate::cel::early_functions(expression.ast()),
						"attribute {name} cannot depend on roles, bodies, responses, LLM or MCP data"
					);
					attributes.insert(name.clone(), expression);
				}
			}
		}
		Ok(Self {
			attributes,
			grants: snapshot.bindings,
		})
	}

	pub(crate) fn expressions(&self) -> impl Iterator<Item = &Expression> {
		self.attributes.values()
	}

	pub(crate) fn resolve<'a>(&'a self, exec: &'a Executor<'a>) -> Value<'a> {
		// Evaluate each attribute once against the original executor. A loop
		// variable named jwt or apiKey in a rule must not shadow verified claims.
		let values: BTreeMap<_, _> = self
			.attributes
			.iter()
			.filter_map(|(k, v)| exec.eval(v).ok().map(|v| (k, v.always_materialize_owned())))
			.collect();
		let roles = self
			.grants
			.iter()
			.filter(|b| {
				b.subjects.iter().any(|s| {
					s.dimensions.iter().all(|(name, want)| {
						values
							.get(name)
							.is_some_and(|value| want.values.iter().any(|w| matches_value(value, w)))
					})
				})
			})
			.flat_map(|b| b.roles.iter().map(String::as_str))
			.collect::<BTreeSet<_>>();
		Value::List(ListValue::PartiallyOwned(
			roles.into_iter().map(Value::from).collect(),
		))
	}
}

fn matches_value(value: &Value<'_>, want: &str) -> bool {
	let check = |s: &str| !s.is_empty() && (want == "*" || want == s);
	let scalar = |v: &Value<'_>| match v.always_materialize().as_ref() {
		Value::String(s) => check(s),
		Value::Bytes(b) => std::str::from_utf8(b.as_ref()).is_ok_and(check),
		Value::Bool(b) => check(if *b { "true" } else { "false" }),
		Value::Int(n) => check(&n.to_string()),
		Value::UInt(n) => check(&n.to_string()),
		_ => false,
	};
	match value {
		Value::List(items) => items.as_ref().iter().any(scalar),
		other => scalar(other),
	}
}

// This name cannot be bound by a CEL identifier.
pub(crate) const ROLE_CONTEXT: &str = "@agentgateway/roles";

pub(crate) fn has_role<'a>(ftx: &mut FunctionContext<'a, '_>) -> ResolveResult<'a> {
	let Some(Value::List(roles)) = ftx.vars().resolve(ROLE_CONTEXT) else {
		return Ok(Value::Bool(false));
	};
	for arg in ftx.expr_iter() {
		let value = Value::resolve(arg, ftx.ptx, ftx.vars())?.always_materialize_owned();
		if roles.as_ref().contains(&value) {
			return Ok(Value::Bool(true));
		}
	}
	Ok(Value::Bool(false))
}

#[cfg(test)]
mod tests {
	use super::*;

	#[test]
	fn invalid_or_late_attributes_rejected() {
		for expression in [
			"response.status",
			"request.body",
			"request['body']",
			"request[jwt.field]",
			"request['bodyPrefix']",
			"mcp.tool.name",
			"llm.prompt",
			"ent.has_role('x')",
		] {
			let config = format!(
				"config:\n  standardAttributes:\n    field: {expression}\nroleBindings: [{{roles: [x], subjects: [{{field: a}}]}}]"
			);
			assert!(Bindings::parse(&config).is_err(), "{expression}");
		}
		for binding in [
			"{roles: [], subjects: [{user: bob}]}",
			"{roles: [x], subjects: [{}]}",
			"{roles: [x], subjects: [{unknown: bob}]}",
		] {
			assert!(Bindings::parse(&format!("roleBindings: [{binding}]")).is_err());
		}
	}

	#[test]
	fn scalar_attribute_matching() {
		assert!(matches_value(&Value::Int(1), "1"));
		assert!(matches_value(&Value::Bool(false), "false"));
		assert!(!matches_value(&Value::Float(1.0), "*"));
		assert!(!matches_value(&Value::Null, "*"));
		assert!(!matches_value(&Value::from(""), "*"));
		assert!(!matches_value(&Value::from("Team"), "team"));
	}
}
