import { dump, load } from 'js-yaml';

export const maxSpecBytes = 5 * 1024 * 1024;
const group = 'enterpriseagentgateway.solo.io';
const kind = 'EnterpriseAgentgatewayBackend';
const methods = new Set(['get', 'post', 'put', 'patch', 'delete', 'head', 'options']);
type Obj = Record<string, unknown>;
export type Argument = {
	name: string;
	location: 'path' | 'query' | 'header' | 'body';
	required: boolean;
	schema: Obj;
};
export type Operation = {
	method: string;
	path: string;
	id: string;
	name: string;
	description: string;
	args: Argument[];
};
export type Deployment = {
	name: string;
	upstream: string;
	namespace: string;
	host: string;
	port: number;
	tls: boolean;
};
export type Exposure = {
	name: string;
	namespace: string;
	gateway: string;
	gatewayNamespace: string;
	path: string;
};

function object(x: unknown): Obj {
	if (!x || typeof x !== 'object' || Array.isArray(x)) throw Error('Expected an OpenAPI object.');
	return x as Obj;
}
function text(v: unknown) {
	return typeof v === 'string' ? v.trim() : '';
}
function slug(s: string) {
	return s
		.replace(/([a-z0-9])([A-Z])/g, '$1-$2')
		.toLowerCase()
		.replace(/[^a-z0-9]+/g, '-')
		.replace(/^-|-$/g, '');
}
function validName(s: string, max = 253) {
	if (
		s.length > max ||
		!s
			.split('.')
			.every(part => part.length <= 63 && /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/.test(part)) ||
		(max === 63 && s.includes('.'))
	)
		throw Error('Enter a valid Kubernetes name or namespace.');
}
function checkPath(path: string) {
	if (
		!/^\/(?!\/)/.test(path) ||
		/[?#\\\s%]/.test(path) ||
		path.split('/').some(p => p === '.' || p === '..')
	)
		throw Error('Expected an absolute path without a query, fragment or traversal.');
}

export function importSpec(raw: string, file = '') {
	if (new TextEncoder().encode(raw).length > maxSpecBytes)
		throw Error('OpenAPI files must be at most 5 MiB.');
	const spec = object(load(raw, { maxAliases: 0, maxDepth: 64 }));
	const info = object(spec.info);
	if (!/^3\.\d+\.\d+$/.test(text(spec.openapi)) || !text(info.title) || !text(info.version))
		throw Error('Provide an OpenAPI 3 document with a title and version.');
	const name = slug(file.replace(/\.(json|ya?ml)$/i, '') || text(info.title));
	const deployment: Deployment = {
		name,
		upstream: `${name}-upstream`,
		namespace: 'agentgateway-system',
		host: '',
		port: 0,
		tls: false
	};
	const server = Array.isArray(spec.servers) ? text(spec.servers[0]?.url) : '';
	let prefix = server;
	if (/^https?:\/\//i.test(server)) {
		const url = new URL(server);
		if (url.username || url.password || url.search || url.hash || server.includes('{'))
			throw Error('Use a server URL without credentials, query, fragments or variables.');
		deployment.host = url.hostname;
		deployment.tls = url.protocol === 'https:';
		deployment.port = Number(url.port) || (deployment.tls ? 443 : 80);
		prefix = url.pathname;
	}
	if (prefix) checkPath(prefix);
	prefix = prefix.replace(/\/$/, '');
	// Resolve only local JSON pointers, with bounded expansion across all operations.
	let remaining = 100000;
	let length = maxSpecBytes;
	function account(n: number) {
		length -= n;
		if (--remaining < 0 || length < 0)
			throw Error('Expanded OpenAPI document exceeds import limits.');
	}
	function resolve(value: unknown): Obj {
		account(0);
		const data = object(value);
		if (!Object.hasOwn(data, '$ref')) return data;
		const ref = text(data.$ref);
		if (ref.length > 1024 || !ref.startsWith('#/'))
			throw Error('Only local OpenAPI references are supported.');
		let target: unknown = spec;
		for (const part of ref.slice(2).split('/')) {
			const key = part.replaceAll('~1', '/').replaceAll('~0', '~');
			const record = object(target);
			if (!Object.hasOwn(record, key)) throw Error('Unknown OpenAPI reference.');
			target = record[key];
		}
		const result = object(target);
		if (Object.hasOwn(result, '$ref')) throw Error('Chained OpenAPI references are unsupported.');
		return result;
	}
	function normalizeBounds(data: Obj) {
		for (const [key, exclusive] of [
			['minimum', 'exclusiveMinimum'],
			['maximum', 'exclusiveMaximum']
		]) {
			if (typeof data[exclusive] !== 'boolean') continue;
			if (!text(spec.openapi).startsWith('3.0.') || typeof data[key] !== 'number')
				throw Error('Invalid OpenAPI exclusive bound.');
			if (data[exclusive]) {
				data[exclusive] = data[key];
				delete data[key];
			} else delete data[exclusive];
		}
		return data;
	}
	function schema(value: unknown, depth = 0): unknown {
		account(typeof value === 'string' ? value.length : 0);
		if (depth > 32) throw Error('Schema is too large or recursive.');
		if (Array.isArray(value)) return value.map(v => schema(v, depth + 1));
		if (value && typeof value === 'object')
			return normalizeBounds(
				Object.fromEntries(
					Object.entries(resolve(value)).map(([k, v]) => {
						account(k.length);
						return [k, schema(v, depth + 1)];
					})
				)
			);
		return value;
	}
	function parameters(data: Obj) {
		if (data.parameters === undefined) return [];
		if (!Array.isArray(data.parameters)) throw Error('Expected a list of parameters.');
		return data.parameters.map(resolve);
	}
	const operations: Operation[] = [];
	for (const [path, value] of Object.entries(object(spec.paths))) {
		if (path.startsWith('x-')) continue;
		checkPath(path);
		const item = resolve(value);
		const common = parameters(item);
		for (const [verb, record] of Object.entries(item)) {
			if (!methods.has(verb)) continue;
			const op = object(record);
			if (op.servers || item.servers) throw Error('Use a shared server URL for the operations.');
			if (!Object.keys(object(op.responses)).length)
				throw Error('Each operation must declare its responses.');
			if (path.length + prefix.length > 16384) throw Error('Path exceeds the HTTP step limit.');
			account(
				path.length +
					prefix.length +
					text(op.operationId).length +
					text(op.summary).length +
					text(op.description).length
			);
			const method = verb.toUpperCase();
			const id = text(op.operationId) || `${method} ${path}`;
			const args = new Map<string, Argument>();
			for (const p of [...common, ...parameters(op)]) {
				const location = p.in;
				const key = text(p.name);
				if (
					!/^[a-zA-Z_][a-zA-Z0-9_-]*$/.test(key) ||
					['__proto__', 'constructor', 'prototype'].includes(key) ||
					typeof location !== 'string' ||
					!['path', 'query', 'header'].includes(location) ||
					(args.has(key) && args.get(key)?.location !== location)
				)
					throw Error('Use distinct path, query or header parameter names.');
				if (
					location === 'header' &&
					/^(host|authorization|cookie|connection|content-length|transfer-encoding|proxy-.*|x-forwarded-.*)$/i.test(
						key
					)
				)
					throw Error('Configure authentication and transport headers on the backend.');
				if (key.length > 256) throw Error('Parameter name is too long.');
				const source = resolve(p.schema);
				if (
					typeof source.type !== 'string' ||
					!['string', 'integer', 'number', 'boolean'].includes(source.type)
				)
					throw Error('Use scalar path, query and header parameters.');
				const constraints: Obj = {};
				for (const k of [
					'enum',
					'const',
					'pattern',
					'minLength',
					'maxLength',
					'minimum',
					'maximum',
					'exclusiveMinimum',
					'exclusiveMaximum',
					'multipleOf',
					'allOf',
					'oneOf',
					'anyOf',
					'not'
				]) {
					if (Object.hasOwn(source, k)) constraints[k] = schema(source[k]);
				}
				// URL encoding preserves dots. Reject empty, dot and separator segments in the tool schema.
				if (location === 'path' && source.type === 'string') {
					const segment = { minLength: 1, not: { enum: ['.', '..'] }, pattern: '^[^/%\\\\]+$' };
					constraints.allOf = [
						...(Array.isArray(constraints.allOf) ? constraints.allOf : []),
						segment
					];
				}
				const desc = text(p.description) || text(source.description);
				account(key.length + desc.length);
				args.set(key, {
					name: key,
					location: location as Argument['location'],
					required: location === 'path' || p.required === true,
					schema: {
						type: source.type,
						...normalizeBounds(constraints),
						...(desc ? { description: desc } : {})
					}
				});
			}
			if (op.requestBody) {
				const body = resolve(op.requestBody);
				const json = object(body.content)['application/json'];
				if (!json || args.has('body'))
					throw Error('Use an application/json body with a distinct name.');
				args.set('body', {
					name: 'body',
					location: 'body',
					required: body.required === true,
					schema: object(schema(object(json).schema))
				});
			}
			const description = [text(op.summary), text(op.description)].filter(Boolean).join('. ') || id;
			operations.push({ id, name: slug(id), description, path, method, args: [...args.values()] });
		}
	}
	if (!operations.length) throw Error('No supported HTTP operations found.');
	return { operations, deployment, prefix };
}

function tool(op: Operation, prefix: string, upstream: string) {
	const { name, description, args } = op;
	validName(name);
	const required = args.filter(p => p.required).map(p => p.name);
	const properties = Object.fromEntries(args.map(p => [p.name, p.schema]));
	const inputSchema = {
		type: 'object',
		...(args.length ? { properties } : {}),
		...(required.length ? { required } : {})
	};
	const literal = (s: string) => JSON.stringify(s);
	const field = (key: string) => (key.includes('-') ? `input[${literal(key)}]` : `input.${key}`);
	const pathArgs = new Map(args.filter(p => p.location === 'path').map(p => [p.name, p]));
	const parts = (prefix + op.path).split(/\{([^{}]+)\}/).map((s, i) => {
		if (i % 2 === 0) {
			if (/[{}]/.test(s)) throw Error('Malformed path template.');
			return s ? literal(s) : '';
		}
		const p = pathArgs.get(s);
		if (!p) throw Error(`Missing path parameter: ${s}`);
		const v = `string(${field(s)})`;
		return p.schema.type === 'string' ? `url.encode(${v})` : v;
	});
	if ([...pathArgs.keys()].some(k => !op.path.includes(`{${k}}`)))
		throw Error('Unused path parameter.');
	const query = args.filter(p => p.location === 'query');
	if (query.length) {
		const terms = query.map(p => {
			const pair = `${literal(`${p.name}=`)} + url.encode(string(${field(p.name)}))`;
			return p.required ? `[${pair}]` : `(${literal(p.name)} in input ? [${pair}] : [])`;
		});
		parts.push('"?"', `(${terms.join(' + ')}).join("&")`);
	}
	const path = parts.filter(Boolean).join(' + ');
	const headers = args
		.filter(p => p.location === 'header')
		.map(p => ({
			name: p.name,
			value: p.required
				? `string(${field(p.name)})`
				: `${literal(p.name)} in input ? string(${field(p.name)}) : ""`
		}));
	const body = args.find(p => p.location === 'body');
	if (headers.length > 32 || path.length > 16384 || description.length > 1024)
		throw Error('Operation exceeds EnterpriseAgentgatewayBackend limits.');
	const http = {
		backendRef: { group, kind, name: upstream },
		method: op.method,
		path,
		...(headers.length ? { headers } : {}),
		...(body ? { body: body.required ? 'input.body' : '"body" in input ? input.body : null' } : {})
	};
	return {
		name,
		custom: {
			description,
			inputSchema,
			steps: [{ name: 'request', http }],
			output: 'output.request'
		}
	};
}

export function backendResources(d: Deployment, ops: Operation[], prefix: string) {
	validName(d.name);
	validName(d.upstream);
	validName(d.namespace, 63);
	if (d.name === d.upstream) throw Error('Use different names for the two backends.');
	if (
		d.host.length > 253 ||
		!d.host.split('.').every(label => /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/i.test(label)) ||
		!Number.isInteger(d.port) ||
		d.port < 1 ||
		d.port > 65535
	)
		throw Error('Enter an upstream hostname and port (1–65535).');
	if (!ops.length || ops.length > 128 || new Set(ops.map(o => o.name)).size !== ops.length)
		throw Error('Select 1–128 operations with unique tool names.');
	const backend = (name: string, spec: Obj) => ({
		apiVersion: `${group}/v1alpha1`,
		kind,
		metadata: { name, namespace: d.namespace },
		spec
	});
	return [
		backend(d.upstream, {
			...(d.tls ? { policies: { tls: {} } } : {}),
			static: { host: d.host, port: d.port }
		}),
		backend(d.name, { entMcp: { targets: ops.map(op => tool(op, prefix, d.upstream)) } })
	];
}
export function routeResources(d: Deployment, r: Exposure) {
	const { name, namespace, path, gateway, gatewayNamespace } = r;
	validName(name);
	validName(`${name}-cors`);
	validName(namespace, 63);
	validName(gateway);
	validName(gatewayNamespace, 63);
	// Gateway API v1 HTTPPathMatch PathPrefix is a literal, not an OpenAPI template.
	if (
		path.length > 1024 ||
		!path.startsWith('/') ||
		path.includes('//') ||
		!/^([-A-Za-z0-9/._~!$&'()*+,;=:@]|%[a-fA-F0-9]{2})+$/.test(path) ||
		/%2f/i.test(path) ||
		path.split('/').some(p => ['.', '..'].includes(p.replace(/%2e/gi, '.')))
	)
		throw Error('Invalid HTTPRoute PathPrefix.');
	const metadata = { name, namespace };
	const parentRefs = [
		{ name: gateway, ...(gatewayNamespace !== namespace ? { namespace: gatewayNamespace } : {}) }
	];
	const matches = [{ path: { type: 'PathPrefix', value: path } }];
	const backendRefs = [
		{ group, kind, name: d.name, ...(d.namespace !== namespace ? { namespace: d.namespace } : {}) }
	];
	const targetRefs = [{ group: 'gateway.networking.k8s.io', kind: 'HTTPRoute', name }];
	const cors = { allowOrigins: ['*'], allowMethods: ['*'], allowHeaders: ['*'] };
	return [
		{
			apiVersion: 'gateway.networking.k8s.io/v1',
			kind: 'HTTPRoute',
			metadata,
			spec: { parentRefs, rules: [{ matches, backendRefs }] }
		},
		{
			apiVersion: 'agentgateway.dev/v1alpha1',
			kind: 'AgentgatewayPolicy',
			metadata: { ...metadata, name: `${name}-cors` },
			spec: { targetRefs, traffic: { cors } }
		}
	];
}
export function manifests(resources: unknown[]) {
	return resources.map(r => dump(r, { lineWidth: -1 })).join('---\n');
}
