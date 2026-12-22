import type { BudgetEntry, BudgetRow } from '@/budgetRows';
import type { Quote } from '@/currency';
export type DraftEntry = Omit<BudgetEntry, 'subject'> & {
	pairs: [string, string][];
	preserveEmptySubject?: boolean;
	conversion?: { quote: Quote; input: string };
};
export type Draft = { name: string; namespace: string; items: DraftEntry[] };
export type Problem = { message: string; index?: number };

export function blankEntry(managed: boolean): DraftEntry {
	return {
		name: '',
		pairs: [],
		limit: { amount: '', unit: managed ? 'USD' : 'Tokens' },
		window: managed ? { unit: 'Month' } : { rolling: '24h' },
		onBudgetExceeded: managed ? 'Audit' : 'Block'
	};
}

export function draftFor(row: BudgetRow): Draft {
	const entries = 'budgets' in row.value ? row.value.budgets : [row.value];
	return {
		name: row.id,
		namespace: row.namespace ?? '',
		items: entries.map(({ subject, ...rest }) => ({
			...rest,
			preserveEmptySubject: !!subject && Object.keys(subject).length === 0,
			pairs: Object.entries(subject ?? {})
		}))
	};
}

function validAmount({ amount, unit }: BudgetEntry['limit'], managed: boolean) {
	const match = /^(0|[1-9]\d{0,19})(?:\.(\d{1,9}))?$/.exec(amount);
	if (!match || (match[2] && (managed || unit === 'Tokens'))) return false;
	const value = BigInt(match[1] + (match[2] ?? '').padEnd(9, '0'));
	const max = managed
		? (unit === 'USD' ? 18446744073709n : 4294967295n) * 1000000000n
		: 9223372036854775807n * (unit === 'USD' ? 1n : 1000000000n);
	return value > 0n && value <= max;
}

const invalidSubject = (s: string) => s === '<missing>' || /[|^`]/.test(s);
export function validateDraft(
	draft: Draft,
	managed: boolean,
	dimensions?: Set<string>
): Problem | undefined {
	const { name, items } = draft;
	if (
		managed &&
		(!draft.namespace ||
			name.length > 253 ||
			!name.split('.').every(part => /^[a-z0-9](?:[-a-z0-9]*[a-z0-9])?$/.test(part)))
	)
		return { message: 'Select a namespace and enter a lowercase DNS name for the budget.' };
	if (!items.length || items.length > (managed ? 64 : 1))
		return { message: 'Invalid number of budget entries.' };
	const names = new Set<string>();
	const scopes = new Set<string>();
	for (const [index, item] of items.entries()) {
		const problem = (message: string) => ({ message, index });
		if (!item.name.trim() || (managed && !/^[a-zA-Z0-9][a-zA-Z0-9-]{0,252}$/.test(item.name)))
			return problem(
				managed
					? 'Use a unique entry name starting with a letter or digit. Only letters, digits and hyphens are allowed.'
					: 'Enter a name.'
			);
		if (names.has(item.name)) return problem('Entry names must be unique.');
		names.add(item.name);
		if (managed && item.pairs.length > 16) return problem('Use up to 16 subject pairs.');
		const keys = new Set<string>();
		for (const [key, value] of item.pairs) {
			if (!key.trim() || key !== key.trim() || (dimensions && !dimensions.has(key)))
				return problem('Select a configured dimension.');
			if (keys.has(key)) return problem('Use each dimension only once per entry.');
			keys.add(key);
			if (
				!value ||
				(managed && (invalidSubject(key) || invalidSubject(value) || [...value].length > 256))
			)
				return problem('Enter a valid subject value.');
		}
		if (!validAmount(item.limit, managed))
			return problem(
				!managed && item.limit.unit === 'USD'
					? 'Enter a positive USD amount with up to nine decimal places within the supported range.'
					: 'Enter a positive whole amount within the supported range.'
			);
		if (managed) {
			const window = item.window;
			if (!window?.unit) return problem('Select a reset window.');
			if (
				window.timeZone !== undefined &&
				(window.timeZone.length > 64 ||
					!/^(UTC|[A-Za-z_]+\/[A-Za-z0-9_+-]+(\/[A-Za-z0-9_+-]+)?)$/.test(window.timeZone))
			)
				return problem('Enter a time zone such as UTC or Europe/Paris.');
			if (item.onBudgetExceeded === 'Degrade' && (keys.has('model') || keys.has('provider')))
				return problem(
					'Degrade runs before routing. Use requestedModel instead of model or provider.'
				);
			// CRD equality ignores pair order, defaults alignment to Fixed and excludes timeZone.
			const scope = JSON.stringify([
				item.limit.unit,
				window.unit,
				window.alignment ?? 'Fixed',
				[...item.pairs].sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
			]);
			if (scopes.has(scope))
				return problem(
					'A budget with this subject, unit and window already exists in this resource.'
				);
			scopes.add(scope);
		}
		if (!managed && item.window && !item.window.rolling?.trim())
			return problem('Enter a rolling window or clear it to never reset.');
	}
}

function literal(amount: string) {
	// Never round nanodollars or an int64 token count through a JS number.
	const raw = (JSON as JSON & { rawJSON?: (v: string) => unknown }).rawJSON;
	if (raw) return raw(amount);
	const n = Number(amount);
	if (Number.isSafeInteger(n) && String(n) === amount) return n;
	throw new Error('This browser cannot preserve the amount. Update the browser to continue.');
}

export function budgetBody(draft: Draft, managed: boolean, create: boolean) {
	const budgets = draft.items.map(
		({ pairs, preserveEmptySubject, conversion: _conversion, ...entry }) => {
			if (!validAmount(entry.limit, managed)) throw new Error('Invalid amount');
			return {
				...entry,
				...(pairs.length || preserveEmptySubject ? { subject: Object.fromEntries(pairs) } : {}),
				limit: { ...entry.limit, amount: literal(entry.limit.amount) }
			};
		}
	);
	const value = managed ? { budgets } : budgets[0];
	return JSON.stringify(!managed && create ? { resources: [{ value }] } : { value });
}
