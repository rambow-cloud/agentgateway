import { requestJson } from '@/api/base';
import type { BudgetStatus } from '@/budgetRows';

export type { BudgetStatus } from '@/budgetRows';
export interface BudgetStatusResponse {
	observedAt: number;
	budgets: BudgetStatus[];
}

export function getBudgetStatus() {
	return requestJson<BudgetStatusResponse>('/api/budgets/status');
}
