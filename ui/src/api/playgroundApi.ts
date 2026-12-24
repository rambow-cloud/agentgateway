export function playgroundURL(base: string, action: 'connect' | 'chat' | 'mcp', query: string) {
	if (base && (!base.startsWith('/') || base.startsWith('//') || /[\\?#\s]/.test(base)))
		throw new Error('Playground requires a same-origin API path.');
	return `${base.replace(/\/+$/, '')}/api/playground/${action}?${query}`;
}
export async function sendChatCompletion(args: {
	baseUrl: string;
	route?: { query: string; apiBase: string };
	model: string;
	apiKey?: string;
	useSession?: boolean;
	messages: Array<Record<string, unknown>>;
	tools?: unknown[];
	onText?: (text: string) => void;
	maxTokens?: number;
	disableReasoning?: boolean;
	signal?: AbortSignal;
	headers?: Record<string, string>;
}) {
	const url = args.route
		? playgroundURL(args.route.apiBase, 'chat', args.route.query)
		: `${args.baseUrl.replace(/\/$/, '')}/v1/chat/completions`;
	const headers: Record<string, string> = {
		...(args.route ? { 'X-Requested-With': 'agentgateway' } : args.headers),
		'Content-Type': 'application/json'
	};
	if (args.apiKey) {
		if (args.route) headers['X-Inference-Key'] = args.apiKey;
		else headers.Authorization = `Bearer ${args.apiKey}`;
	}
	const response = await fetch(url, {
		method: 'POST',
		signal: args.signal,
		redirect: 'error',
		referrerPolicy: 'no-referrer',
		credentials: args.route || args.useSession ? 'same-origin' : 'omit',
		headers,
		body: JSON.stringify({
			model: args.model,
			messages: args.messages,
			max_tokens: args.maxTokens,
			reasoning_effort: args.disableReasoning ? 'none' : undefined,
			...(args.tools?.length ? { tools: args.tools, tool_choice: 'auto' } : {}),
			stream: Boolean(args.onText),
			stream_options: args.onText ? { include_usage: true } : undefined
		})
	});
	if (args.route && response.status === 409)
		throw new Error('Route unavailable or changed. Select a current route.');
	if (args.route && response.status === 422)
		throw new Error('Model unavailable or request rejected. Check the selected model and inputs.');
	if (response.status === 403)
		throw new Error('Inference access denied (403). Check your inference credentials.');
	if (
		response.ok &&
		args.onText &&
		response.headers.get('content-type')?.includes('text/event-stream')
	)
		return readCompletion(response, args.onText);
	const text = await response.text();
	const body = parseJsonOrText(text);
	if (!response.ok) {
		const error = body && typeof body === 'object' && 'error' in body && body.error;
		if (
			error &&
			typeof error === 'object' &&
			'message' in error &&
			typeof error.message === 'string'
		) {
			throw new Error(error.message);
		}
		throw new Error(text || `${response.status} ${response.statusText}`);
	}
	if (
		args.onText &&
		!(
			body &&
			typeof body === 'object' &&
			'choices' in body &&
			Array.isArray(body.choices) &&
			body.choices[0]?.message
		)
	)
		throw new Error('The gateway did not return a chat completion.');
	return body;
}

export async function testChatModel(args: {
	useSession: boolean;
	baseUrl: string;
	model: string;
	disableReasoning: boolean;
}) {
	const result = await sendChatCompletion({
		...args,
		messages: [{ role: 'user', content: 'Reply with only OK.' }],
		// Some providers count reasoning tokens against the completion limit.
		maxTokens: 64,
		signal: AbortSignal.timeout(30000)
	});
	if (
		!result ||
		typeof result !== 'object' ||
		!('choices' in result) ||
		!Array.isArray(result.choices) ||
		!result.choices[0]?.message
	) {
		throw new Error('The gateway did not return a chat completion.');
	}
}

function parseJsonOrText(text: string) {
	try {
		return JSON.parse(text) as unknown;
	} catch {
		return text;
	}
}

export const managedMcpVersion = '2025-03-26';
export const connectorMcpVersion = '2025-11-25';
export type McpVersion = typeof managedMcpVersion | typeof connectorMcpVersion;

export type McpAuth = 'session' | 'none' | { bearerToken: string; routeQuery?: string };

export class McpSessionEnded extends Error {}

export async function sendMcpJsonRpc(args: {
	baseUrl: string;
	sessionId?: string;
	version?: McpVersion;
	auth: McpAuth;
	signal?: AbortSignal;
	body: unknown;
}) {
	const headers: Record<string, string> = {
		Accept: 'application/json, text/event-stream',
		'Content-Type': 'application/json'
	};
	if (args.sessionId) headers['mcp-session-id'] = args.sessionId;
	const query = typeof args.auth === 'object' ? args.auth.routeQuery : undefined;
	const url = query ? playgroundURL(args.baseUrl, 'mcp', query) : args.baseUrl;
	const initialize = (args.body as { method?: string } | null)?.method === 'initialize';
	if (query) {
		if (!initialize) headers['MCP-Protocol-Version'] = args.version ?? managedMcpVersion;
		headers['X-Requested-With'] = 'agentgateway';
		if (typeof args.auth === 'object' && args.auth.bearerToken.trim())
			headers['X-Inference-Key'] = args.auth.bearerToken.trim();
	} else if (typeof args.auth === 'object' && args.auth.bearerToken.trim())
		headers.Authorization = `Bearer ${args.auth.bearerToken.trim()}`;
	let response: Response;
	try {
		args.signal?.throwIfAborted();
		response = await fetch(url, {
			referrerPolicy: 'no-referrer',
			signal: args.signal,
			redirect: 'error',
			method: 'POST',
			credentials: query || args.auth === 'session' ? 'same-origin' : 'omit',
			headers,
			body: JSON.stringify(args.body)
		});
	} catch (err) {
		args.signal?.throwIfAborted();
		throw new Error(playgroundFetchErrorMessage(args.baseUrl, err));
	}
	if (query && args.sessionId && !initialize && response.status === 410)
		throw new McpSessionEnded(
			'This MCP session ended. Connect again to refresh the available tools.'
		);
	if (query && response.status === 400) {
		const error = await response.json().catch(() => null);
		if (
			error &&
			typeof error === 'object' &&
			'error' in error &&
			error.error === 'elicitation_required'
		)
			throw new Error(
				'Authorization required. This console cannot complete the pending authorization. Ask your administrator for the trusted authorization portal, authorize as the route token owner, then retry.'
			);
	}
	if (query && !response.ok)
		throw new Error(
			response.status === 409
				? 'Route unavailable or changed. Select a current route.'
				: response.status === 403
					? 'Access denied. Check your route token.'
					: `MCP gateway request failed (${response.status}).`
		);
	const text = await response.text();
	if (!response.ok) {
		throw new Error(
			text || `MCP gateway returned ${response.status} ${response.statusText} from ${args.baseUrl}`
		);
	}
	let body = parseMcpResponse(text, response.headers.get('content-type') ?? '');
	if (query && response.status !== 202) {
		const id = (args.body as { id?: number }).id;
		const rpc = (Array.isArray(body) ? body : [body]).find(
			r => r?.jsonrpc === '2.0' && r.id === id
		);
		if (!rpc || (!rpc.result && !rpc.error)) throw Error('Invalid MCP response.');
		if (rpc.error) throw Error(String(rpc.error.message || 'MCP request failed.'));
		if (
			initialize &&
			rpc.result?.protocolVersion !== managedMcpVersion &&
			!(args.version === connectorMcpVersion && rpc.result?.protocolVersion === connectorMcpVersion)
		)
			throw new Error('Unsupported MCP protocol version.');
		body = rpc;
	}
	return {
		sessionId: response.headers.get('mcp-session-id'),
		body,
		status: response.status
	};
}

function playgroundFetchErrorMessage(url: string, err: unknown) {
	const browserMessage = err instanceof Error ? err.message : String(err);
	return `Could not reach ${url}: ${browserMessage}`;
}

function parseMcpResponse(text: string, contentType: string) {
	if (!text.trim()) return null;
	if (contentType.includes('text/event-stream')) {
		const events = text
			.split(/\r?\n\r?\n/)
			.map(event =>
				event
					.split('\n')
					.filter(line => line.startsWith('data:'))
					.map(line => line.slice(5).trim())
					.join('\n')
			)
			.filter(Boolean)
			.map(parseJsonOrText);
		return events.length === 1 ? events[0] : events;
	}
	return parseJsonOrText(text);
}

// A chunk may split a UTF-8 code point or contain several SSE events. Only
// commit the assistant message after the upstream terminates the stream.
async function readCompletion(response: Response, update: (text: string) => void) {
	if (!response.body) throw new Error('Empty response stream.');
	const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
	let buffer = '';
	let content = '';
	let usage: unknown;
	let finish: string | undefined;
	try {
		while (true) {
			const { value, done } = await reader.read();
			if (done) throw new Error('The response stream ended before [DONE].');
			buffer += value;
			while (true) {
				const boundary = /\r?\n\r?\n/.exec(buffer);
				if (!boundary) break;
				const data = buffer
					.slice(0, boundary.index)
					.split(/\r?\n/)
					.filter(line => line.startsWith('data:'))
					.map(line => line.slice(5).trimStart())
					.join('\n')
					.trim();
				buffer = buffer.slice(boundary.index + boundary[0].length);
				if (!data) continue;
				if (data === '[DONE]') {
					if (!content && !finish) throw new Error('No chat completion received.');
					return {
						choices: [{ message: { role: 'assistant', content }, finish_reason: finish }],
						usage
					};
				}
				const frame = JSON.parse(data);
				if (frame.error) throw new Error('The gateway reported a streaming error.');
				if (frame.usage) usage = frame.usage;
				const choice = frame.choices?.[0];
				if (choice?.finish_reason) finish = choice.finish_reason;
				const delta = choice?.delta?.content;
				if (typeof delta === 'string') {
					content += delta;
					update(content);
				}
			}
		}
	} finally {
		void reader.cancel().catch(() => {});
	}
}
