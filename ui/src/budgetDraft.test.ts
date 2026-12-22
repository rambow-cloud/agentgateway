import assert from 'node:assert/strict';
import { test } from 'node:test';

import { blankEntry, budgetBody, type Draft, draftFor, validateDraft } from '#budgetDraft.ts';

const dimensions = new Set(['virtualKey', 'user']);
const global = (): Draft => ({
	name: 'global',
	namespace: 'agentgateway-system',
	items: [
		{
			...blankEntry(true),
			name: 'global',
			limit: { amount: '1000000', unit: 'USD' },
			onBudgetExceeded: 'Block'
		}
	]
});

test('global and per-key defaults match the tutorial wire format', () => {
	const draft = global();
	assert.equal(validateDraft(draft, true, dimensions), undefined);
	assert.deepEqual(JSON.parse(budgetBody(draft, true, true)), {
		value: {
			budgets: [
				{
					name: 'global',
					limit: { amount: 1000000, unit: 'USD' },
					window: { unit: 'Month' },
					onBudgetExceeded: 'Block'
				}
			]
		}
	});
	const entry = {
		name: 'per-key-default',
		subject: { virtualKey: '*' },
		limit: { amount: '25', unit: 'Tokens' as const },
		window: { unit: 'Day' as const },
		onBudgetExceeded: 'Block' as const,
		onUnresolvedSubject: 'Allow',
		notifications: [
			{ thresholdPercent: 90, channels: [{ type: 'Webhook', url: 'https://example.test' }] }
		]
	};
	const edited = draftFor({
		kind: 'llm.budget',
		source: 'managed',
		id: 'per-key-budgets',
		namespace: draft.namespace,
		value: { budgets: [entry, { ...entry, name: 'specific', subject: { virtualKey: 'a' } }] }
	});
	edited.items[1].limit = { ...entry.limit, amount: '50' };
	assert.equal(validateDraft(edited, true, dimensions), undefined);
	const saved = JSON.parse(budgetBody(edited, true, false)).value.budgets;
	assert.deepEqual(saved[0], { ...entry, limit: { amount: 25, unit: 'Tokens' } });
	assert.equal(saved[1].limit.amount, 50);
});
test('native limits, unique names and subjects fail on the affected row', () => {
	const draft = global();
	const check = () => validateDraft(draft, true, dimensions);
	draft.items.push({ ...draft.items[0] });
	assert.equal(check()?.index, 1);
	const entry = draft.items[1];
	entry.name = 'per-key';
	for (const key of ['unconfigured', 'user']) {
		entry.pairs = [
			['user', '*'],
			[key, 'alice']
		];
		assert.equal(check()?.index, 1);
	}
	entry.pairs = [['user', '<missing>']];
	assert.equal(check()?.index, 1);
	entry.pairs = [['user', '*']];
	for (const amount of ['0', '-1', '1.2', '18446744073710', '1e4', 'NaN']) {
		entry.limit = { amount, unit: 'USD' };
		assert.equal(check()?.index, 1);
	}
	entry.limit = { unit: 'Tokens', amount: '4294967296' };
	assert.equal(check()?.index, 1);
	draft.items = Array.from({ length: 64 }, (_, i) => ({
		...global().items[0],
		name: `e${i}`,
		pairs: [['user', String(i)]]
	}));
	assert.equal(check(), undefined);
	draft.items.push(global().items[0]);
	assert.ok(check());
});
test('standalone preserves integer and decimal literals and never-reset windows', () => {
	const draft = global();
	const item = draft.items[0];
	item.window = undefined;
	for (const [unit, amount] of [
		['Tokens', '9223372036854775807'],
		['USD', '1000000000.000000001']
	] as const) {
		item.limit = { unit, amount };
		assert.equal(validateDraft(draft, false, dimensions), undefined);
		const body = budgetBody(draft, false, true);
		assert.ok(body.includes(`"amount":${amount}`));
		assert.equal(JSON.parse(body).resources[0].value.window, undefined);
	}
});

test('native CEL restrictions apply regardless of subject order or implicit fixed alignment', () => {
	const draft = global();
	const first = draft.items[0];
	first.pairs = [
		['user', 'a'],
		['virtualKey', 'b']
	];
	const other = { ...first, name: 'other', pairs: first.pairs.slice().reverse() };
	draft.items.push(other);
	other.window = { unit: 'Month', alignment: 'Fixed' };
	assert.match(validateDraft(draft, true, dimensions)?.message ?? '', /subject, unit and window/);
	other.window = { unit: 'Month', alignment: 'Calendar', timeZone: 'UTC' };
	assert.equal(validateDraft(draft, true, dimensions), undefined);
	other.window = undefined;
	assert.equal(validateDraft(draft, true, dimensions)?.index, 1);
	for (const key of ['model', 'provider']) {
		first.pairs = [[key, 'x']];
		first.onBudgetExceeded = 'Degrade';
		assert.match(validateDraft(draft, true, new Set([key]))?.message ?? '', /Degrade/);
	}
});
test('fine grained managers can retain keys without access to dimension expressions', () => {
	const draft = global();
	draft.items[0].pairs = [['virtualKey', '*']];
	assert.equal(validateDraft(draft, true), undefined);
	assert.equal(validateDraft(draft, true, new Set())?.index, 0);
	draft.items[0].pairs = [['', '*']];
	assert.equal(validateDraft(draft, true)?.index, 0);
});
