import { requestApi, requestJson } from '@/api/base';
import type {
	AnalyticsSummaryRequest,
	AnalyticsSummaryResponse,
	LogEntry,
	SearchLogsRequest,
	SearchLogsResponse,
	TailEvent
} from '@/types';

/** Every HTTP status that counts as a failed request. */
export const errorStatuses = Array.from({ length: 200 }, (_, index) => 400 + index);

export function searchLogs(request: SearchLogsRequest) {
	return requestJson<SearchLogsResponse>('/api/logs/search', {
		method: 'POST',
		headers: { 'X-Requested-With': 'agentgateway' },
		body: JSON.stringify(request)
	});
}

export function getLog(id: string) {
	return requestJson<{ log: LogEntry | null }>('/api/logs/get', {
		method: 'POST',
		headers: { 'X-Requested-With': 'agentgateway' },
		body: JSON.stringify({ id, includePayload: true })
	});
}

export function analyticsSummary(request: AnalyticsSummaryRequest, signal?: AbortSignal) {
	return requestJson<AnalyticsSummaryResponse>('/api/logs/analytics/summary', {
		method: 'POST',
		headers: { 'X-Requested-With': 'agentgateway' },
		body: JSON.stringify(request),
		signal
	});
}

export async function* streamLogs(
	request: SearchLogsRequest,
	signal: AbortSignal
): AsyncGenerator<TailEvent> {
	const response = await requestApi('/api/logs/tail', {
		method: 'POST',
		headers: { 'Content-Type': 'application/json' },
		body: JSON.stringify({ ...request, includeAttributes: true }),
		signal
	});
	if (!response.ok || !response.body) {
		const message = (await response.text().catch(() => '')).trim();
		throw new Error(message || `Log stream failed (${response.status})`);
	}

	const reader = response.body.getReader();
	const decoder = new TextDecoder();
	let buffer = '';

	try {
		while (true) {
			const { value, done } = await reader.read();
			if (done) break;
			buffer += decoder.decode(value, { stream: true });
			const events = buffer.split(/\r?\n\r?\n/);
			buffer = events.pop() ?? '';
			for (const raw of events) {
				let eventName = '';
				const dataLines: string[] = [];
				for (const line of raw.split(/\r?\n/)) {
					if (line.startsWith('event:')) {
						eventName = line.slice(6).trim();
					} else if (line.startsWith('data:')) {
						dataLines.push(line.slice(5).trimStart());
					}
				}
				const data = dataLines.join('\n');
				if (eventName === 'log' && data) {
					yield JSON.parse(data) as TailEvent;
				}
				if (eventName === 'error' && data) {
					throw new Error(JSON.parse(data).message ?? 'log stream failed');
				}
			}
		}
	} finally {
		void reader.cancel().catch(() => {});
	}
}
