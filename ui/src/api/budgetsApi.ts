import { requestJson } from '@/api/base';
import { requestConfigWrite } from '@/api/configApi';
import { budgetBody, type Draft } from '@/budgetDraft';
import type { BudgetRow, BudgetStatus } from '@/budgetRows';

export type BudgetNamespaces = {
	cluster: string;
	partial: boolean;
	namespaces: { name: string; covered: boolean }[];
};

export function getBudgetNamespaces() {
	return requestJson<BudgetNamespaces>('/api/config/budget-namespaces');
}

export function writeBudget(row: BudgetRow | undefined, draft?: Draft, cluster?: string) {
	const managed = !!cluster;
	if (
		row &&
		(!row.resourceVersion || (row.source === 'managed' && !row.editable) || row.cluster !== cluster)
	)
		throw new Error('Refresh the budget before editing.');
	const path = '/api/config/resources/llm.budget';
	const name = encodeURIComponent(row?.id ?? draft?.name ?? '');
	const init: RequestInit = {
		method: draft ? 'PUT' : 'DELETE',
		headers: {
			...(row ? { 'If-Match': row.resourceVersion ?? '' } : { 'If-None-Match': '*' }),
			'X-Requested-With': 'agentgateway'
		},
		body: draft ? budgetBody(draft, managed, !row) : undefined
	};
	if (!cluster) return requestConfigWrite(row ? `${path}/${name}` : path, init);
	const params = new URLSearchParams({
		cluster,
		namespace: row?.namespace ?? draft?.namespace ?? ''
	});
	return requestJson(`${path}/${name}?${params}`, init);
}

export type { BudgetStatus } from '@/budgetRows';
export interface BudgetStatusResponse {
	observedAt: number;
	budgets: BudgetStatus[];
}

export function getBudgetStatus() {
	return requestJson<BudgetStatusResponse>('/api/budgets/status');
}

export function resetBudget(row: BudgetRow, status: BudgetStatus) {
	if (!row.resetVersion || !status.subject || row.source === 'managed')
		throw new Error('Refresh the budget before resetting usage.');
	return requestJson('/api/budgets/reset', {
		method: 'POST',
		headers: { 'If-Match': row.resetVersion, 'X-Requested-With': 'agentgateway' },
		body: JSON.stringify({
			name: row.id,
			subject: status.subject,
			windowStart: status.window.start
		})
	});
}
