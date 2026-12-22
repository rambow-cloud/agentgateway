import assert from 'node:assert/strict';
import { test } from 'node:test';

import { playgroundURL, sendChatCompletion, sendMcpJsonRpc } from '#api/playgroundApi.ts';

const options = {
	baseUrl: 'https://gateway.example.test/',
	model: 'team/fast',
	messages: [{ role: 'user', content: 'hello' }]
};
function stream(data: string) {
	const bytes = new TextEncoder().encode(data);
	return new Response(
		new ReadableStream({
			start(controller) {
				for (const byte of bytes) controller.enqueue(Uint8Array.of(byte));
				controller.close();
			}
		}),
		{ headers: { 'Content-Type': 'text/event-stream; charset=utf-8' } }
	);
}
test('incremental UTF-8, mixed delimiters and separate usage frame', async t => {
	const updates: string[] = [];
	t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
		assert.equal(url, 'https://gateway.example.test/v1/chat/completions');
		assert.equal(init.credentials, 'omit');
		assert.equal(init.redirect, 'error');
		assert.equal(new Headers(init.headers).get('authorization'), 'Bearer inference');
		assert.deepEqual(JSON.parse(String(init.body)), {
			model: 'team/fast',
			messages: options.messages,
			stream: true,
			stream_options: { include_usage: true }
		});
		return stream(
			':keepalive\r\n\r\ndata: {"choices":[{"delta":{"content":"你好"}}]}\r\n\r\ndata: {"choices":[{"delta":{"content":"!"},"finish_reason":"stop"}]}\n\ndata: {"choices":[],"usage":{"total_tokens":12}}\n\ndata: [DONE]\n\n'
		);
	});
	const result = await sendChatCompletion({
		...options,
		apiKey: 'inference',
		onText: s => updates.push(s)
	});
	assert.deepEqual(updates, ['你好', '你好!']);
	assert.deepEqual(result, {
		choices: [{ message: { role: 'assistant', content: '你好!' }, finish_reason: 'stop' }],
		usage: { total_tokens: 12 }
	});
});
test('truncated stream, gateway errors, invalid fallback and access denial cannot be mistaken for responses', async t => {
	const responses = [
		stream('data: {"choices":[{"delta":{"content":"incomplete"}}]}\n\n'),
		stream('data: {"error":{"message":"private"}}\n\n'),
		new Response('login'),
		new Response('private', { status: 403 })
	];
	t.mock.method(globalThis, 'fetch', async () => responses.shift());
	for (const error of [/before \[DONE\]/, /streaming error/, /did not return/, /denied \(403\)/])
		await assert.rejects(sendChatCompletion({ ...options, onText: () => {} }), error);
});
test('non-streaming providers remain usable and cancellation propagates', async t => {
	const body = { choices: [{ message: { role: 'assistant', content: 'ok' } }] };
	t.mock.method(globalThis, 'fetch', async (_url: string, init: RequestInit) => {
		init.signal?.throwIfAborted();
		return Response.json(body);
	});
	assert.deepEqual(await sendChatCompletion({ ...options, onText: () => {} }), body);
	for (const name of ['AbortError', 'TimeoutError']) {
		const signal = AbortSignal.abort(new DOMException('stopped', name));
		await assert.rejects(sendChatCompletion({ ...options, signal }), { name });
	}
});

test('aborting an MCP call stops the fetch and prevents follow-up calls', async t => {
	const controller = new AbortController();
	let count = 0;
	t.mock.method(globalThis, 'fetch', (_url: string, init: RequestInit) => {
		count++;
		assert.equal(init.signal, controller.signal);
		return new Promise((_, reject) =>
			controller.signal.addEventListener('abort', () => reject(controller.signal.reason))
		);
	});
	const send = () =>
		sendMcpJsonRpc({
			baseUrl: options.baseUrl,
			auth: 'none',
			signal: controller.signal,
			body: { method: 'tools/list' }
		});
	const pending = send();
	controller.abort();
	await assert.rejects(pending, { name: 'AbortError' });
	await assert.rejects(send(), { name: 'AbortError' });
	assert.equal(count, 1);
});

test('routing uses the same API prefix and reports route and model errors separately', async t => {
	const route = { query: 'uid=test', apiBase: '/proxy' };
	assert.equal(
		playgroundURL(route.apiBase, 'connect', route.query),
		'/proxy/api/playground/connect?uid=test'
	);
	for (const base of ['//external.test', 'https://other.test', '/\\other.test'])
		assert.throws(() => playgroundURL(base, 'chat', ''));
	let status = 409;
	t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
		assert.equal(url, '/proxy/api/playground/chat?uid=test');
		assert.equal(new Headers(init.headers).get('X-Inference-Key'), 'inference');
		assert.equal(new Headers(init.headers).has('Authorization'), false);
		return new Response(null, { status });
	});
	const send = () => sendChatCompletion({ ...options, apiKey: 'inference', route });
	await assert.rejects(send(), /Route unavailable/);
	status = 422;
	await assert.rejects(send(), /Model unavailable/);
});

test('managed MCP requests use only the current proxy, session and separate route secret', async t => {
	const args = {
		baseUrl: '/proxy',
		sessionId: 'mcp-session',
		auth: { bearerToken: 'route-key', routeQuery: 'uid=abc' },
		body: { jsonrpc: '2.0', id: 2, method: 'tools/list' }
	};
	t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
		assert.equal(url, '/proxy/api/playground/mcp?uid=abc');
		assert.equal(init.credentials, 'same-origin');
		assert.equal(init.redirect, 'error');
		const headers = new Headers(init.headers);
		assert.equal(headers.get('authorization'), null);
		assert.equal(headers.get('x-requested-with'), 'agentgateway');
		assert.equal(headers.get('x-inference-key'), 'route-key');
		assert.equal(headers.get('mcp-session-id'), 'mcp-session');
		assert.equal(headers.get('mcp-protocol-version'), '2025-03-26');
		return stream(
			'data: {"method":"notifications/progress"}\r\n\r\ndata: {"jsonrpc":"2.0","id":2,"result":{"tools":[]}}\r\n\r\n'
		);
	});
	await assert.rejects(
		sendMcpJsonRpc({ ...args, baseUrl: 'https://other.example/' }),
		/same-origin/
	);
	assert.deepEqual((await sendMcpJsonRpc(args)).body, {
		jsonrpc: '2.0',
		id: 2,
		result: { tools: [] }
	});
	await assert.rejects(sendMcpJsonRpc({ ...args, body: { id: 3 } }), /Invalid MCP response/);
});

test('managed MCP rejects an unsupported negotiated protocol before proceeding', async t => {
	t.mock.method(globalThis, 'fetch', async (_: string, init: RequestInit) => {
		assert.equal(new Headers(init.headers).has('MCP-Protocol-Version'), false);
		return Response.json({ jsonrpc: '2.0', id: 1, result: { protocolVersion: 'unknown' } });
	});
	await assert.rejects(
		sendMcpJsonRpc({
			baseUrl: '/proxy',
			auth: { bearerToken: '', routeQuery: 'uid=abc' },
			body: { jsonrpc: '2.0', id: 1, method: 'initialize' }
		}),
		/Unsupported MCP protocol/
	);
});
