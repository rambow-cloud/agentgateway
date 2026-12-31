import { ensureOk, requestJson, requestJsonApi } from '@/api/base';

export type SpendDimension = 'provider' | 'model' | 'user' | 'virtualKey' | 'route' | 'namespace';

export interface SpendFilters {
	provider?: string[];
	model?: string[];
	user?: string[];
	virtualKey?: string[];
	route?: string[];
	namespace?: string[];
	attributes?: Record<string, string[]>;
}

export interface SpendRequest {
	timeRange: {
		from: string;
		to: string;
	};
	bucketSeconds?: number;
	groupBy: SpendDimension;
	filters?: SpendFilters;
	currency?: string;
}

export interface SpendGroupRow {
	key: string;
	spendUsd: number;
	requests: number;
	errors: number;
	unpricedRequests: number;
	inputTokens: number;
	outputTokens: number;
	cacheReadTokens: number;
	cacheWriteTokens: number;
	totalTokens: number;
}

export interface SpendSeriesBucket {
	start: string;
	totalUsd: number;
	requests: number;
	byGroup: Record<string, number>;
}

export interface SpendResponse {
	timeRange: { from: string; to: string };
	bucketSeconds: number;
	groupBy: string;
	currency: string;
	costSource: string;
	updatedAt: string;
	totalSpendUsd: number;
	totalRequests: number;
	totalTokens: number;
	unpricedRequests: number;
	groups: SpendGroupRow[];
	series: SpendSeriesBucket[];
}

export function querySpend(request: SpendRequest, signal?: AbortSignal) {
	return requestJson<SpendResponse>('/api/costs/spend', {
		method: 'POST',
		headers: { 'X-Requested-With': 'agentgateway' },
		body: JSON.stringify(request),
		signal
	});
}

export async function exportSpendCsv(request: SpendRequest, signal?: AbortSignal): Promise<string> {
	const response = await ensureOk(
		await requestJsonApi('/api/costs/spend/export', {
			method: 'POST',
			headers: { 'X-Requested-With': 'agentgateway' },
			body: JSON.stringify(request),
			signal
		})
	);
	return response.text();
}
