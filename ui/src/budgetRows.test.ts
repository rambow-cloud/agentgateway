import assert from 'node:assert/strict';
import { test } from 'node:test';

import {
	type BudgetRow,
	budgetLimit,
	budgetPeriod,
	budgetRatio,
	budgetState,
	currentUsage,
	decimalAmount,
	entries,
	filterBudgets,
	nearLimit,
	stillEditable,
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
const window = { start: 0, end: null, expired: false };
const active = { ...base, budgetStatus: { window, usage: { exceeded: false } } } as BudgetRow;
const exceeded = {
	...base,
	id: 'engineering',
	budgetStatus: { window, usage: { exceeded: true } }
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

test('polling retains drafts across version conflicts but removes them on revocation or recreation', () => {
	const original: BudgetRow = {
		kind: 'llm.budget',
		source: 'managed',
		uid: 'one',
		id: 'global',
		namespace: 'a',
		resourceVersion: '1',
		editable: true,
		value: { budgets: [] }
	};
	assert.ok(stillEditable(original, [{ ...original, resourceVersion: '2' }]));
	for (const patch of [
		{ editable: false },
		{ uid: 'two' },
		{ partial: true },
		{ namespace: 'b' },
		{ resourceVersion: undefined }
	])
		assert.ok(!stillEditable(original, [{ ...original, ...patch }]));
	assert.ok(!stillEditable(original, []));
});
test('wire decimals retain exact nanodollars and integral token amounts', () => {
	for (const [input, expected] of [
		['25.0', '25'],
		['1e-9', '0.000000001'],
		['1.200E+2', '120'],
		['0.0001', '0.0001'],
		['9.007199254740993e15', '9007199254740993'],
		['0.00', '0']
	])
		assert.equal(decimalAmount(input), expected);
});

test('only current authorized measurements contribute to multi-entry totals', () => {
	assert.ok(active.budgetStatus);
	const usage = {
		used: '1',
		remaining: '9',
		exceeded: false,
		start: 0,
		end: Date.now() + 60000,
		observed: Date.now()
	};
	const row: BudgetRow = {
		...base,
		enforced: 'True',
		value: { budgets: [entry, { ...entry, name: 'other' }] },
		entryUsage: { weekly: usage, other: usage }
	};
	assert.equal(budgetState(row), 'within');
	assert.equal(budgetState({ ...row, partial: true }), 'unknown');
	assert.equal(budgetState({ ...row, enforced: 'Unknown' }), 'unknown');
	assert.equal(budgetState({ ...row, entryUsage: { weekly: usage } }), 'unknown');
	assert.equal(
		budgetState({ ...row, entryUsage: { weekly: { ...usage, exceeded: true } } }),
		'exceeded'
	);
	assert.equal(
		budgetState({
			...row,
			entryUsage: { weekly: usage, other: { ...usage, end: Date.now(), exceeded: true } }
		}),
		'unknown'
	);
	assert.equal(
		budgetState({
			...active,
			budgetStatus: { ...active.budgetStatus, window: { ...window, durationMs: 1, expired: true } }
		}),
		'unknown'
	);
});

test('filter by a custom dimension and its value across budget sources', () => {
	const value = { ...entry, subject: { costCenter: 'research' } };
	const local: BudgetRow = { kind: 'llm.budget', id: 'personal', source: 'file', value };
	const managed: BudgetRow = { ...base, value: { budgets: [entry, { ...value, name: 'daily' }] } };
	const rows = [base, local, managed];
	for (const query of ['COSTCENTER', 'research', 'costCenter = research']) {
		assert.deepEqual(filterBudgets(rows, 'all', query), [local, managed]);
	}
});

test('independent scope allowances are never added together', () => {
	const measured = (used: string, expired = false) => ({
		window: { ...window, expired },
		usage: { used, exceeded: Number(used) >= 100 }
	});
	const row = {
		...base,
		source: 'file',
		budgetScopes: [measured('8'), measured('95'), measured('110', true)]
	} as unknown as BudgetRow;
	assert.equal(currentUsage(row, entry)?.used, '95');
	assert.equal(budgetState(row), 'within');
	assert.equal(budgetState({ ...row, budgetScopes: [] }), 'unknown');
});

test('scope severity uses exact decimal thresholds and large token counts', () => {
	assert.equal(nearLimit('0.08', '0.10'), true);
	assert.equal(nearLimit('0.079999999999999999999', '0.1'), false);
	const row = {
		...base,
		source: 'file',
		budgetScopes: [
			{ window, usage: { used: '9007199254740992', exceeded: false } },
			{ window, usage: { used: '9007199254740993', exceeded: true } }
		]
	} as unknown as BudgetRow;
	assert.equal(budgetState(row), 'exceeded');
});

test('nearLimit and budgetRatio handle invalid amounts, zero limits, and >28 fractional digits', () => {
	assert.equal(nearLimit('—', '10'), false);
	assert.equal(nearLimit('10', '—'), false);
	assert.equal(nearLimit('10', '0'), false);
	assert.equal(nearLimit('0.12345678901234567890123456789', '1'), false);
	assert.equal(budgetRatio('—', '10'), undefined);
	assert.equal(budgetRatio('10', '0'), undefined);
	assert.equal(budgetRatio('9007199254740993', '18014398509481986'), 0.5);
	assert.equal(budgetRatio('80', '100'), 0.8);
});
