import assert from 'node:assert/strict';
import { test } from 'node:test';

import {
	type BudgetRow,
	budgetLimit,
	budgetPeriod,
	budgetState,
	entries,
	filterBudgets,
	validateBudgetRows
} from '#budgetRows.ts';

const entry = {
	name: 'weekly',
	limit: { amount: '9007199254740993', unit: 'Tokens' },
	window: { unit: 'Week' },
	onBudgetExceeded: 'Block'
} as const;
const base: BudgetRow = {
	kind: 'llm.budget',
	id: 'shared',
	value: { budgets: [entry] },
	source: 'managed',
	namespace: 'platform',
	cluster: 'mgmt'
};
const active = { ...base, budgetStatus: { usage: { exceeded: false } } } as BudgetRow;
const exceeded = {
	...base,
	id: 'engineering',
	budgetStatus: { usage: { exceeded: true } }
} as BudgetRow;
test('counts only measured budgets and keeps a disabled budget searchable', () => {
	const rows = [active, exceeded, { ...active, enforced: 'False' as const }];
	assert.deepEqual(rows.map(budgetState), ['within', 'exceeded', 'inactive']);
	assert.deepEqual(filterBudgets(rows, 'within', 'MGMT/Platform'), [active]);
	assert.deepEqual(filterBudgets(rows, 'exceeded', 'weekly'), [exceeded]);
	assert.equal(filterBudgets(rows, 'all', '').length, 3);
	assert.equal(filterBudgets(rows, 'all', 'missing').length, 0);
	assert.equal(budgetState({ ...active, partial: true }), 'unknown');
	assert.equal(budgetState(base), 'unknown');
});
test('shows both resource shapes, exact amounts, rolling and calendar resets', () => {
	assert.deepEqual(entries({ ...base, value: entry }), entries(base));
	assert.equal(budgetLimit(entry), '9,007,199,254,740,993 tokens');
	assert.equal(
		budgetLimit({ ...entry, limit: { amount: '1000000000.000000001', unit: 'USD' } }),
		'$1,000,000,000.000000001'
	);
	assert.equal(budgetPeriod(entry), 'Weekly');
	assert.equal(budgetPeriod({ ...entry, window: { rolling: '30m' } }), 'Rolling 30m');
	assert.equal(
		budgetPeriod({
			...entry,
			window: { unit: 'Month', alignment: 'Calendar', timeZone: 'Asia/Shanghai' }
		}),
		'Calendar month · Asia/Shanghai'
	);
});

test('invalid edits do not reach table renderers', () => {
	validateBudgetRows([base]);
	for (const change of [
		{ onBudgetExceeded: undefined },
		{ limit: null },
		{ subject: { user: {} } }
	]) {
		assert.throws(() =>
			validateBudgetRows([{ ...base, value: { ...entry, ...change } } as unknown as BudgetRow])
		);
	}
});
