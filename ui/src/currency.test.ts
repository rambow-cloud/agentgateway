import assert from 'node:assert/strict';
import { test } from 'node:test';

import { blankEntry, budgetBody } from '#budgetDraft.ts';
import { fromDollars, toDollars } from '#currency.ts';

const quote = { date: '2026-12-21', code: 'EUR', local: '1', usd: '1.25' };
test('ECB cross rates round once to nearest USD without floating point', () => {
	assert.equal(toDollars('10', quote), '13');
	assert.equal(toDollars('9.9999999999', quote), '12');
	assert.equal(toDollars('0.01', quote), '0');
	assert.equal(fromDollars('13', quote), '10.40');
	const jpy = { ...quote, local: '150', code: 'JPY' };
	assert.equal(toDollars('1200', jpy), '10');
	assert.equal(fromDollars('18446744073709', jpy), '2213609288845080.00');
	for (const bad of ['0', '-1', '', '1e4', 'NaN'])
		assert.equal(toDollars('10', { ...quote, local: bad }), '');
});
test('display currency and typed decimals never reach the CRD', () => {
	const entry = {
		...blankEntry(true),
		name: 'shared',
		conversion: { quote, input: '10' },
		limit: { amount: '13', unit: 'USD' as const }
	};
	const body = budgetBody({ name: 'shared', namespace: 'team', items: [entry] }, true, true);
	assert.deepEqual(JSON.parse(body).value.budgets[0], {
		name: 'shared',
		limit: { unit: 'USD', amount: 13 },
		window: { unit: 'Month' },
		onBudgetExceeded: 'Audit'
	});
});
