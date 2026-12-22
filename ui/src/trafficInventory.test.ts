import assert from 'node:assert/strict';
import { test } from 'node:test';

import { localGateways, localListeners } from '#trafficInventory.ts';

test('local listeners inherit their gateway port and infer protocol without exposing TLS material', () => {
	const tls = { cert: 'server.pem', key: 'private.key' };
	assert.deepEqual(localListeners('web', { port: 443, tls }), [
		{ name: 'web', port: 443, protocol: 'HTTPS', hostname: undefined, conditions: undefined }
	]);
	const named = localListeners('web', {
		port: 8080,
		listeners: [{ name: 'api', hostname: 'api.example', tls }, { protocol: 'TCP' }]
	});
	assert.deepEqual(
		named.map(l => [l.name, l.port, l.protocol]),
		[
			['api', 8080, 'HTTPS'],
			['listener1', 8080, 'TCP']
		]
	);
	assert.deepEqual(localGateways(), ['default']);
	assert.deepEqual(localGateways('web/api'), ['web/api']);
});
