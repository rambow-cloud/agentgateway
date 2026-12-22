import type { BudgetEntry, ConfigResource } from '@/api/configResourcesApi';

export type BudgetRow = ConfigResource<'llm.budget'>;
export type BudgetFilter = 'all' | 'within' | 'exceeded';

export function entries(row: BudgetRow) {
	return 'budgets' in row.value ? row.value.budgets : [row.value];
}

export function scope(row: BudgetRow) {
	return row.namespace
		? [row.cluster, row.namespace].filter(Boolean).join('/')
		: row.source === 'file'
			? 'Configuration file'
			: 'Database';
}

export function budgetState(row: BudgetRow) {
	if (row.enforced === 'False') return 'inactive';
	if (row.partial || !row.budgetStatus) return 'unknown';
	return row.budgetStatus.usage.exceeded ? 'exceeded' : 'within';
}

export function filterBudgets(rows: BudgetRow[], filter: BudgetFilter, search: string) {
	const query = search.trim().toLowerCase();
	return rows.filter(
		row =>
			(filter === 'all' || budgetState(row) === filter) &&
			[row.id, scope(row), ...entries(row).map(e => e.name)].some(value =>
				value.toLowerCase().includes(query)
			)
	);
}

const periods = { Day: 'Daily', Week: 'Weekly', Month: 'Monthly', Year: 'Yearly' };
export function budgetPeriod({ window }: BudgetEntry) {
	if (!window) return 'Never resets';
	if (window.unit)
		return window.alignment === 'Calendar'
			? `Calendar ${window.unit.toLowerCase()} · ${window.timeZone ?? 'UTC'}`
			: periods[window.unit];
	return `Rolling ${window.rolling}`;
}

export function budgetLimit({ limit: { unit, amount } }: BudgetEntry) {
	const match = /^(\d+)(?:\.(\d+))?$/.exec(amount);
	if (!match) return amount;
	const whole = BigInt(match[1]).toLocaleString('en-US');
	return unit === 'Tokens' ? `${whole} tokens` : `$${whole}.${(match[2] ?? '').padEnd(2, '0')}`;
}
