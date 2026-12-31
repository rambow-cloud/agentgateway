export interface BudgetNotificationChannel {
	type: 'Webhook' | 'Slack' | (string & {});
	url: string;
	name?: string;
}

export interface BudgetNotification {
	thresholdPercent: number;
	channels: BudgetNotificationChannel[];
}

export interface BudgetEntry {
	name: string;
	subject?: Record<string, string>;
	limit: { amount: string; unit: 'USD' | 'Tokens' };
	window?: {
		rolling?: string;
		unit?: 'Day' | 'Week' | 'Month' | 'Year';
		alignment?: 'Calendar' | 'Fixed';
		timeZone?: string;
	};
	onBudgetExceeded: 'Audit' | 'Block' | 'Degrade';
	notifications?: BudgetNotification[];
}

export interface BudgetStatus {
	subject?: Record<string, string>;
	apiKeyName: string;
	name: string;
	limit: {
		unit: 'USD' | 'Tokens';
		amount: string;
	};
	usage: {
		used: string;
		remaining: string;
		exceeded: boolean;
	};
	window: {
		start: number;
		/** Null for a budget without a window, which never resets. */
		end: number | null;
		durationMs: number | null;
		expired: boolean;
	};
	onBudgetExceeded: 'Audit' | 'Block';
	updatedAt: number;
}

type EntryUsage = BudgetStatus['usage'] & {
	start: number;
	end: number | null;
	observed: number;
	subjects?: number;
};

export interface BudgetMetadata {
	entryUsage?: Record<string, EntryUsage>;
	editable?: boolean;
	resourceVersion?: string;
	partial?: boolean;
	enforced?: 'True' | 'False' | 'Unknown';
	reason?: string;
	partiallyValid?: boolean;
	entryWarnings?: Record<string, string[]>;
	budgetStatus?: BudgetStatus;
	budgetScopes?: BudgetStatus[];
	resetVersion?: string;
}
export interface BudgetRow extends BudgetMetadata {
	uid?: string;
	kind: 'llm.budget';
	id: string;
	namespace?: string;
	cluster?: string;
	source: 'file' | 'database' | 'managed';
	value: BudgetEntry | { budgets: BudgetEntry[] };
}
export type BudgetFilter = 'all' | 'within' | 'exceeded';

export function entries(row: BudgetRow) {
	return 'budgets' in row.value ? row.value.budgets : [row.value];
}

// Expand a wire number such as 1e-9 or 25.0 without rounding through a double.
export function decimalAmount(text: string) {
	const match = /^(\d+)(?:\.(\d+))?(?:e([+-]?\d+))?$/i.exec(text);
	if (!match) return text;
	const [, integer, fraction = '', exponent = '0'] = match;
	const point = integer.length + Number(exponent);
	if (Math.abs(point) > 100) return text;
	const digits = integer + fraction;
	const whole =
		point <= 0
			? '0'
			: digits
					.padEnd(point, '0')
					.slice(0, point)
					.replace(/^0+(?=\d)/, '');
	const rest = ('0'.repeat(Math.max(-point, 0)) + digits.slice(Math.max(0, point))).replace(
		/0+$/,
		''
	);
	return rest ? `${whole}.${rest}` : whole;
}

export function stillEditable(original: BudgetRow, rows: BudgetRow[]) {
	return rows.some(
		row =>
			row.id === original.id &&
			row.cluster === original.cluster &&
			row.namespace === original.namespace &&
			row.source === original.source &&
			row.uid === original.uid &&
			!!row.resourceVersion &&
			!row.partial &&
			(row.source !== 'managed' || row.editable)
	);
}

// The file may have changed since the last successful gateway reload.
export function validateBudgetRows(rows: BudgetRow[]) {
	for (const row of rows) {
		const items = entries(row);
		if (
			!items.length ||
			items.some(
				e =>
					typeof e.name !== 'string' ||
					!['Audit', 'Block', 'Degrade'].includes(e.onBudgetExceeded) ||
					typeof e.limit?.amount !== 'string' ||
					!['USD', 'Tokens'].includes(e.limit.unit) ||
					Object.values(e.subject ?? {}).some(value => typeof value !== 'string') ||
					(e.window?.unit !== undefined && !Object.hasOwn(periods, e.window.unit))
			)
		) {
			throw new Error('Invalid budget configuration');
		}
	}
}

export function scope(row: BudgetRow) {
	return row.namespace
		? [row.cluster, row.namespace].filter(Boolean).join('/')
		: row.source === 'file'
			? 'Configuration file'
			: 'Database';
}

// The gateway uses decimal amounts with up to 28 fractional places. Compare
// exact values even when token counts exceed Number.MAX_SAFE_INTEGER.
function scaled(amount: string): bigint | undefined {
	const normalized = decimalAmount(amount).trim();
	if (!/^\d+(?:\.\d+)?$/.test(normalized)) return undefined;
	const [whole, fraction = ''] = normalized.split('.');
	return BigInt(whole + fraction.slice(0, 28).padEnd(28, '0'));
}

export function budgetRatio(used: string, limit: string): number | undefined {
	const u = scaled(used);
	const l = scaled(limit);
	if (u === undefined || l === undefined || l <= 0n) return undefined;
	const bps = (u * 10000n) / l;
	return Number(bps) / 10000;
}

export function nearLimit(used: string, limit: string) {
	const u = scaled(used);
	const l = scaled(limit);
	if (u === undefined || l === undefined || l <= 0n) return false;
	return u * 5n >= l * 4n;
}

export function currentUsage(row: BudgetRow, entry: BudgetEntry): EntryUsage | undefined {
	if (row.partial || row.enforced === 'False') return;
	// A wildcard has one allowance per resolved subject. The summary shows the
	// highest observed usage, never the sum of independent allowances.
	const status =
		row.budgetStatus ??
		row.budgetScopes?.reduce<BudgetStatus | undefined>(
			(highest, s) =>
				s.window.expired
					? highest
					: !highest || (scaled(s.usage.used) ?? -1n) > (scaled(highest.usage.used) ?? -1n)
						? s
						: highest,
			undefined
		);
	const usage =
		status && !status.window.expired
			? {
					...status.usage,
					start: status.window.start,
					end: status.window.end,
					observed: status.updatedAt,
					subjects: row.budgetScopes?.length
				}
			: row.enforced === 'True' && row.entryUsage && Object.hasOwn(row.entryUsage, entry.name)
				? row.entryUsage[entry.name]
				: undefined;
	const now = Date.now();
	if (usage && usage.start <= now && (usage.end === null || usage.end > now)) return usage;
}

export function budgetState(row: BudgetRow) {
	if (row.enforced === 'False') return 'inactive';
	const measurements = entries(row).map(entry => currentUsage(row, entry));
	if (measurements.some(m => m?.exceeded)) return 'exceeded';
	return measurements.length && measurements.every(Boolean) ? 'within' : 'unknown';
}

export function filterBudgets(rows: BudgetRow[], filter: BudgetFilter, search: string) {
	const query = search.trim().toLowerCase();
	return rows.filter(
		row =>
			(filter === 'all' || budgetState(row) === filter) &&
			[
				row.id,
				scope(row),
				...entries(row).flatMap(e => [
					e.name,
					...Object.entries(e.subject ?? {}).map(([key, value]) => `${key} = ${value}`)
				])
			].some(value => value.toLowerCase().includes(query))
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
