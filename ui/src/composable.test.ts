import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { loadAll } from 'js-yaml';

import {
	backendResources,
	importSpec,
	manifests,
	maxSpecBytes,
	routeResources
} from '#composable.ts';

const read = (name: string) =>
	readFileSync(new URL(`../tests/composable/${name}`, import.meta.url), 'utf8');
const raw = read('petstore.json');
const { deployment: d, operations: ops, prefix } = importSpec(raw, 'petstore.json');
const route = {
	name: 'petstore-route',
	namespace: d.namespace,
	path: '/petstore-mcp',
	gateway: 'agentgateway-proxy',
	gatewayNamespace: d.namespace
};
test('Petstore manifests match the four published resources including CEL and TLS', () => {
	const result = manifests([...backendResources(d, ops, prefix), ...routeResources(d, route)]);
	assert.deepEqual(loadAll(result), loadAll(read('petstore.yaml')));
});
test('subset and cross-namespace references preserve resource identity', () => {
	const yaml = manifests(backendResources(d, ops.slice(1), prefix));
	assert.doesNotMatch(yaml, /get-inventory/);
	assert.match(yaml, /get-pet-by-id/);
	const [r] = routeResources(d, { ...route, namespace: 'tools' });
	assert.equal(r.spec.parentRefs?.[0].namespace, d.namespace);
	assert.equal(r.spec.rules?.[0].backendRefs[0].namespace, d.namespace);
});
test('relative server requires explicit host and port, plain HTTP does not add TLS', () => {
	const spec = importSpec(raw.replace('https://petstore3.swagger.io', ''));
	assert.equal(spec.prefix, prefix);
	assert.throws(() => backendResources(spec.deployment, ops, prefix));
	const http = importSpec(raw.replace('https:', 'http:'));
	assert.equal(http.deployment.port, 80);
	assert.doesNotMatch(manifests(backendResources(http.deployment, ops, prefix)), /tls:/);
});
test('reject invalid or ambiguous deployment and import inputs', () => {
	assert.throws(() => importSpec('x'.repeat(maxSpecBytes + 1)));
	assert.throws(() => importSpec('a: &a [*a]'));
	assert.throws(() => importSpec(raw.replace('https://', 'https://user:key@')));
	assert.throws(() =>
		importSpec(raw.replace('"type": "integer"', '"$ref":"https://example.invalid/schema"'))
	);
	assert.throws(() => backendResources(d, [], prefix));
	assert.throws(() => backendResources(d, [ops[0], ops[0]], prefix));
	assert.throws(() => backendResources(d, [{ ...ops[1], args: [] }], prefix));
	assert.throws(() => backendResources({ ...d, port: 65536 }, ops, prefix));
	assert.throws(() => backendResources({ ...d, upstream: d.name }, ops, prefix));
	assert.throws(() => routeResources(d, { ...route, path: '//other' }));
});
test('local JSON request schema and optional query expressions', () => {
	const input = `openapi: 3.1.0
info: {title: Demo, version: "1"}
components:
  schemas:
    New: {type: object, properties: {count: {type: integer}}}
paths:
  /store:
    post:
      operationId: createItem
      responses: {"200": {description: ok}}
      parameters:
        - {name: dry-run, in: query, schema: {type: boolean}}
      requestBody:
        required: true
        content:
          application/json:
            schema: {$ref: "#/components/schemas/New"}
`;
	const { operations } = importSpec(input);
	const result = manifests(backendResources(d, operations, ''));
	assert.match(result, /count:/);
	assert.match(result, /input.body/);
	assert.match(result, /dry-run/);
	assert.doesNotMatch(result, /\$ref/);
	assert.throws(() => importSpec(input.replace('dry-run', 'x"); bad(')));
});

test('keep OpenAPI constraints and forbid empty, dot and separator path segments', () => {
	const spec = importSpec(
		raw.replace('"type": "integer"', '"type":"string","enum":["cat","dog"],"pattern":"^[a-z]+$"')
	);
	const param = spec.operations[1].args[0].schema;
	assert.deepEqual(param.enum, ['cat', 'dog']);
	assert.equal(param.pattern, '^[a-z]+$');
	const [segment] = param.allOf as Array<{
		minLength: number;
		not: { enum: string[] };
		pattern: string;
	}>;
	const allows = (s: string) =>
		s.length >= segment.minLength &&
		!segment.not.enum.includes(s) &&
		new RegExp(segment.pattern).test(s);
	for (const bad of ['', '.', '..', 'a/b', 'a\\b', '%2e%2e']) assert.equal(allows(bad), false);
	assert.ok(allows('dog'));
});
test('HTTPRoute prefixes use Gateway API literal paths and length limits', () => {
	for (const path of [
		'/pets//other',
		'/pet/{petId}',
		'/' + 'a'.repeat(1024),
		'/pets/..',
		'/%2E.',
		'/pets%2Fother',
		'/abc%',
		'/bad?query'
	])
		assert.throws(() => routeResources(d, { ...route, path }));
	for (const path of ['/', '/pets%20list', '/' + 'a'.repeat(1023)])
		assert.doesNotThrow(() => routeResources(d, { ...route, path }));
});

test('OpenAPI 3.0 exclusive bounds become numeric in arguments and nested JSON bodies', () => {
	const param = {
		type: 'integer',
		minimum: 0,
		exclusiveMinimum: true,
		maximum: 8,
		exclusiveMaximum: false
	};
	const spec = JSON.parse(raw);
	const operation = spec.paths['/pet/{petId}'].get;
	operation.parameters[0].schema = param;
	operation.requestBody = {
		content: { 'application/json': { schema: { type: 'object', properties: { limit: param } } } }
	};
	const args = importSpec(JSON.stringify(spec)).operations[1].args;
	const expected = { type: 'integer', exclusiveMinimum: 0, maximum: 8 };
	assert.deepEqual(args[0].schema, { ...expected, description: 'ID of pet to return' });
	assert.deepEqual(args[1].schema.properties, { limit: expected });
	spec.openapi = '3.1.0';
	operation.parameters[0].schema = expected;
	delete operation.requestBody;
	assert.equal(importSpec(JSON.stringify(spec)).operations[1].args[0].schema.exclusiveMinimum, 0);
});
