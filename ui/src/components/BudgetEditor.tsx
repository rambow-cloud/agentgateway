import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Button, Drawer, Input, Modal, Radio, Select } from 'antd';
import { ChevronDown, Info, Plus, Trash2, Wallet } from 'lucide-react';
import { useContext, useState } from 'react';

import { ApiError } from '@/api/base';
import { type BudgetNamespaces, getBudgetNamespaces, writeBudget } from '@/api/budgetsApi';
import { getDimensions } from '@/api/dimensionsApi';
import {
	blankEntry,
	budgetBody,
	type Draft,
	type DraftEntry,
	draftFor,
	type Problem,
	validateDraft
} from '@/budgetDraft';
import { type BudgetRow, budgetLimit, budgetPeriod } from '@/budgetRows';
import { BudgetWindow } from '@/components/BudgetWindow';
import { CurrencyContext, DisplayLimit } from '@/components/CostCurrency';
import { StatusBanner } from '@/components/Primitives';
import { fromDollars, toDollars } from '@/currency';
import { invalidateConfigViews } from '@/hooks';

import '@/components/BudgetEditor.css';

export type BudgetAction = { row?: BudgetRow; remove?: boolean };
type Option = { value: string; label: string };
const periods: Option[] = [
	{ value: 'Day', label: 'Daily (24 hours)' },
	{ value: 'Week', label: 'Weekly (7 days)' },
	{ value: 'Month', label: 'Monthly (30 days)' },
	{ value: 'Year', label: 'Yearly (365 days)' },
	{ value: 'CalendarMonth', label: 'Calendar month' },
	{ value: 'CalendarYear', label: 'Calendar year' }
];
const labels: Record<string, string> = {
	user: 'User',
	group: 'Group',
	session: 'Session',
	virtualKey: 'Virtual Key',
	model: 'Model',
	provider: 'Provider'
};

function SubjectFields({
	entry,
	managed,
	dimensions,
	change
}: {
	entry: DraftEntry;
	managed: boolean;
	dimensions?: Option[];
	change: (next: Partial<DraftEntry>) => void;
}) {
	const pairs = entry.pairs;
	const update = (index: number, next: [string, string]) =>
		change({ pairs: pairs.map((pair, i) => (i === index ? next : pair)) });
	return (
		<section className="budget-subjects">
			<strong>{managed ? 'Subject' : 'Applies to'}</strong>
			<p>
				{managed
					? 'Scope this entry to matching request attributes, each key used at most once. Dimensions come from your agentgateway budget-dimensions ConfigMap.'
					: 'Every matcher must match. With no matchers, the budget applies to every request.'}
			</p>
			{managed && !pairs.length && (
				<p>Applies to all requests. Add a key/value pair to scope it.</p>
			)}
			{pairs.map(([key, value], i) => (
				// biome-ignore lint/suspicious/noArrayIndexKey: Controlled pairs have no identity until a dimension is chosen.
				<div className="budget-fields" key={i}>
					{dimensions ? (
						<Select
							aria-label="Dimension"
							placeholder="Dimension"
							value={key || undefined}
							options={dimensions.map(o => ({
								...o,
								disabled: o.value !== key && pairs.some(([other]) => other === o.value)
							}))}
							onChange={k => update(i, [k, ''])}
						/>
					) : (
						<Input
							aria-label="Dimension"
							placeholder="Dimension ID"
							value={key}
							onChange={e => update(i, [e.target.value, value])}
						/>
					)}
					<Select
						aria-label="Subject value type"
						value={value === '*' ? 'wildcard' : 'custom'}
						options={[
							{ value: 'custom', label: 'Custom...' },
							{ value: 'wildcard', label: 'Each value (*)' }
						]}
						onChange={kind => update(i, [key, kind === 'wildcard' ? '*' : ''])}
					/>
					<Input
						aria-label="Subject value"
						placeholder="Value or *"
						value={value}
						onChange={e => update(i, [key, e.target.value])}
					/>
					<Button
						aria-label="Remove subject pair"
						icon={<Trash2 size={15} />}
						onClick={() => change({ pairs: pairs.filter((_, j) => j !== i) })}
					/>
				</div>
			))}
			<Button
				className="add-pair"
				icon={<Plus size={14} />}
				disabled={
					(dimensions && pairs.length >= dimensions.length) || (managed && pairs.length >= 16)
				}
				onClick={() => change({ pairs: [...pairs, ['', '']] })}
			>
				{managed ? 'Add subject pair' : 'Add matcher'}
			</Button>
		</section>
	);
}

function EntryFields({
	entry,
	managed,
	dimensions,
	editing,
	change
}: {
	entry: DraftEntry;
	managed: boolean;
	dimensions?: Option[];
	editing: boolean;
	change: (next: Partial<DraftEntry>) => void;
}) {
	const { window, limit, onBudgetExceeded } = entry;
	const currency = useContext(CurrencyContext);
	const quote = managed && limit.unit === 'USD' ? currency : undefined;
	const amount = quote
		? entry.conversion?.quote === quote
			? entry.conversion.input
			: fromDollars(limit.amount, quote)
		: limit.amount;
	const unit = (
		<label htmlFor="budget-limit-unit">
			{managed ? 'Unit' : 'Limit unit'}
			<Select
				id="budget-limit-unit"
				aria-label="Limit unit"
				value={limit.unit}
				options={['USD', 'Tokens'].map(value => ({ value }))}
				onChange={unit =>
					change({ limit: { amount: currency ? '' : limit.amount, unit }, conversion: undefined })
				}
			/>
		</label>
	);
	const subject = <SubjectFields {...{ entry, managed, dimensions, change }} />;
	const action = (onBudgetExceeded: DraftEntry['onBudgetExceeded']) => change({ onBudgetExceeded });
	return (
		<>
			<label htmlFor="budget-entry-name" className="entry-name">
				{managed ? 'Entry Name (required)' : 'Name'}
				{managed && <p>A unique name for this rule.</p>}
				<Input
					id="budget-entry-name"
					aria-label="Entry Name"
					disabled={editing && !managed}
					value={entry.name}
					onChange={e => change({ name: e.target.value })}
				/>
				{!managed && <p>Stable identifier used for accounting.</p>}
			</label>
			{managed && (
				<>
					{subject}
					<strong>Limit</strong>
					<p>
						Daily, weekly, monthly and yearly resets use 24-hour, 7-day, 30-day and 365-day windows.
						Calendar resets follow the selected time zone.
					</p>
				</>
			)}
			<div className="budget-fields">
				{!managed && unit}
				<label htmlFor="budget-limit-amount">
					{managed
						? `Amount (${limit.unit === 'Tokens' ? 'tokens' : (quote?.code ?? 'USD')}) (required)`
						: 'Limit amount'}
					<Input
						id="budget-limit-amount"
						aria-label="Limit amount"
						inputMode="decimal"
						value={amount}
						onChange={e => {
							const input = e.target.value;
							change({
								limit: { ...limit, amount: quote ? toDollars(input, quote) : input },
								conversion: quote ? { quote, input } : undefined
							});
						}}
					/>
					{quote && amount && (
						<p>
							{!limit.amount || limit.amount === '0'
								? 'Enter an amount that rounds to at least $1.'
								: `Saves as ${budgetLimit(entry)} USD`}
						</p>
					)}
				</label>
				{managed ? (
					<>
						{unit}
						<label htmlFor="budget-rolling-resets">
							Rolling Resets
							<Select
								id="budget-rolling-resets"
								aria-label="Rolling Resets"
								options={periods}
								value={(window?.alignment === 'Calendar' ? 'Calendar' : '') + (window?.unit ?? '')}
								onChange={value => {
									const unit = value.replace('Calendar', '') as NonNullable<
										DraftEntry['window']
									>['unit'];
									change({
										window: value.startsWith('Calendar')
											? { unit, alignment: 'Calendar', timeZone: window?.timeZone ?? 'UTC' }
											: { unit }
									});
								}}
							/>
						</label>
						<label htmlFor="budget-when-exceeded">
							When exceeded
							<Select
								id="budget-when-exceeded"
								aria-label="When exceeded"
								options={['Audit', 'Block', 'Degrade'].map(value => ({
									value,
									label: value.toUpperCase()
								}))}
								value={onBudgetExceeded}
								onChange={action}
							/>
						</label>
					</>
				) : (
					<label htmlFor="budget-rolling-window">
						Rolling window
						<Input
							id="budget-rolling-window"
							aria-label="Rolling window"
							value={window?.rolling ?? ''}
							onChange={e =>
								change({ window: e.target.value ? { rolling: e.target.value } : undefined })
							}
						/>
						<p>Examples: 1h, 24h, 7d, or 30d. Leave empty for a fixed budget that never resets.</p>
					</label>
				)}
			</div>
			{window?.alignment === 'Calendar' && (
				<label htmlFor="budget-time-zone">
					Time zone
					<Input
						id="budget-time-zone"
						aria-label="Time zone"
						value={window.timeZone ?? 'UTC'}
						onChange={e => change({ window: { ...window, timeZone: e.target.value } })}
					/>
				</label>
			)}
			<BudgetWindow window={window} editing />
			{editing && <p>Changing the reset period or calendar time zone starts a new allowance.</p>}
			{!managed && (
				<>
					<strong>When the limit is reached</strong>
					<Radio.Group
						className="budget-fields"
						onChange={e => action(e.target.value)}
						value={onBudgetExceeded}
					>
						<Radio value="Block">
							Block requests<p>Return 429 when the budget is exceeded.</p>
						</Radio>
						<Radio value="Audit">
							Audit only<p>Continue serving and record the exceeded budget.</p>
						</Radio>
					</Radio.Group>
					{subject}
				</>
			)}
		</>
	);
}

function ExamplePolicy({ namespace }: { namespace: string }) {
	const [open, setOpen] = useState(false);
	return (
		<div className="budget-policy">
			<Info size={18} />
			<div>
				<strong>
					Budgets can only be created in a namespace covered by an enabled budget-enforcement
					policy.
				</strong>
				<p>
					Apply an EnterpriseAgentgatewayPolicy to enforce the selected namespace, then create your
					budget.
				</p>
			</div>
			<Button onClick={() => setOpen(true)}>View Example Policy</Button>
			<Modal open={open} title="Example policy" onCancel={() => setOpen(false)} footer={null}>
				<p>Replace httpbun with your route and apply this policy in the same namespace.</p>
				<pre>{`apiVersion: enterpriseagentgateway.solo.io/v1alpha1
kind: EnterpriseAgentgatewayPolicy
metadata:
  name: budget-enforcement
  namespace: ${namespace || 'agentgateway-system'}
spec:
  targetRefs:
  - group: gateway.networking.k8s.io
    kind: HTTPRoute
    name: httpbun
  traffic:
    entBudgetEnforcement: {}`}</pre>
			</Modal>
		</div>
	);
}

export function BudgetEditor({
	action,
	options,
	accessKey,
	canReadDimensions,
	close
}: {
	action: BudgetAction;
	options?: BudgetNamespaces;
	accessKey: string;
	canReadDimensions: boolean;
	close: () => void;
}) {
	const { row, remove } = action;
	const managed = !!options;
	const [draft, setDraft] = useState<Draft>(() =>
		row
			? draftFor(row)
			: {
					name: '',
					namespace:
						options?.namespaces.find(o => o.covered)?.name ?? options?.namespaces[0]?.name ?? '',
					items: [blankEntry(managed)]
				}
	);
	const [active, setActive] = useState(0);
	const [issue, setIssue] = useState<Problem>();
	const [preview, setPreview] = useState<{ before: string; after: string }>();
	const query = useQuery({
		queryKey: ['budgetDimensions', accessKey],
		queryFn: getDimensions,
		enabled: canReadDimensions && !remove,
		retry: false,
		gcTime: 0,
		refetchOnMount: 'always'
	});
	const configured = query.isError ? undefined : query.data?.value;
	const dims = new Map(
		(managed ? ['model', 'provider'] : ['model', 'provider', 'user', 'group', 'session']).map(
			key => [key, labels[key]]
		)
	);
	for (const d of [...(configured?.hierarchy ?? []), ...(configured?.attributes ?? [])])
		dims.set(d.id, d.displayName || (Object.hasOwn(labels, d.id) ? labels[d.id] : d.id));
	const dimensions = canReadDimensions
		? Array.from(dims, ([value, label]) => ({ value, label }))
		: undefined;
	const client = useQueryClient();
	const save = useMutation({
		mutationFn: async () => {
			if (!row && options) {
				const fresh = await getBudgetNamespaces();
				if (
					fresh.cluster !== options.cluster ||
					!fresh.namespaces.some(ns => ns.name === draft.namespace && ns.covered)
				)
					throw new Error('Budget coverage changed. Check the namespace and policy.');
			}
			return writeBudget(row, remove ? undefined : draft, options?.cluster);
		},
		onSuccess: async () => {
			await invalidateConfigViews(client);
			close();
		},
		onError: err => {
			const index = /budgets\[(\d+)\]/.exec(err.message)?.[1];
			if (index !== undefined) setActive(Number(index));
		}
	});
	const status = save.error instanceof ApiError ? save.error.status : 0;
	const stale = !!row && (status === 409 || status === 412 || status === 404);
	const error = save.error && (
		<StatusBanner
			state="bad"
			title={
				stale
					? 'Budget changed'
					: status === 403
						? 'Write access unavailable'
						: 'Could not save budget'
			}
			action={
				stale ? (
					<Button
						onClick={() => {
							void invalidateConfigViews(client);
							close();
						}}
					>
						Reload budgets
					</Button>
				) : undefined
			}
		>
			{stale
				? 'This budget changed or already exists. Reloading discards this draft.'
				: status === 403
					? 'Check write permissions and the budget source.'
					: status === 409
						? 'A budget with this name already exists. Choose a different name.'
						: save.error.message}
		</StatusBanner>
	);
	if (remove)
		return (
			<Modal
				open
				title={`Delete ${draft.name}?`}
				okText="Delete budget"
				okButtonProps={{ danger: true, disabled: stale }}
				confirmLoading={save.isPending}
				onOk={() => save.mutate()}
				onCancel={() => {
					if (!save.isPending) close();
				}}
			>
				{error}
				<p>
					All {draft.items.length} entries in this budget will be removed
					{draft.namespace ? ` from ${draft.namespace}` : ''}.
				</p>
			</Modal>
		);
	const changed = (patch: Partial<Draft>) => {
		setDraft({ ...draft, ...patch });
		setIssue(undefined);
		if (save.isError && !stale) save.reset();
	};
	const covered =
		!managed || !!row || options.namespaces.some(o => o.name === draft.namespace && o.covered);
	const submit = (diff = false) => {
		const problem = validateDraft(draft, managed, dimensions ? new Set(dims.keys()) : undefined);
		if (problem) {
			setIssue(problem);
			setActive(problem.index ?? 0);
			return;
		}
		if (diff) {
			try {
				setPreview({
					before: row ? budgetBody(draftFor(row), false, false) : 'No existing budget',
					after: budgetBody(draft, managed, false)
				});
			} catch {
				setIssue({ message: 'This browser cannot preserve the amount.' });
			}
		} else save.mutate();
	};
	const title = row
		? managed
			? 'Edit Budget'
			: 'Edit budget'
		: managed
			? 'Create Budget'
			: 'Create budget';
	const footer = (
		<div className="budget-footer">
			<Button disabled={save.isPending} onClick={close}>
				Cancel
			</Button>
			{!managed && (
				<Button disabled={save.isPending} onClick={() => submit(true)}>
					View diff
				</Button>
			)}
			<Button
				type="primary"
				disabled={!covered || stale || query.isFetching}
				loading={save.isPending}
				onClick={() => submit()}
			>
				{row ? 'Save changes' : title}
			</Button>
		</div>
	);
	const form = (
		<div className="budget-form" inert={save.isPending}>
			{managed && (
				<>
					<div className="budget-fields">
						<label htmlFor="budget-budget-name">
							Budget Name
							<Input
								disabled={!!row}
								id="budget-budget-name"
								aria-label="Budget Name"
								value={draft.name}
								onChange={e => changed({ name: e.target.value })}
							/>
						</label>
						<label htmlFor="budget-namespace">
							Namespace
							<Select
								id="budget-namespace"
								aria-label="Namespace"
								disabled={!!row}
								value={draft.namespace || undefined}
								onChange={namespace => changed({ namespace })}
								options={options.namespaces.map(o => ({ value: o.name, label: o.name }))}
							/>
							<p>{covered ? '' : 'Coverage not confirmed in the watched namespaces.'}</p>
						</label>
					</div>
					{options.partial && (
						<StatusBanner state="warn" title="Budget discovery incomplete">
							Some namespaces could not be checked.
						</StatusBanner>
					)}
					<ExamplePolicy namespace={draft.namespace} />
					<header>
						<div>
							<h3>Entries</h3>
							<p>Each entry is enforced independently over its own window.</p>
						</div>
						<Button
							disabled={draft.items.length >= 64}
							icon={<Plus size={14} />}
							onClick={() => {
								changed({ items: [...draft.items, blankEntry(true)] });
								setActive(draft.items.length);
							}}
						>
							Add entry
						</Button>
					</header>
					{draft.items.length === 64 && <p>Maximum of 64 entries reached.</p>}
				</>
			)}
			{query.isError && (
				<StatusBanner state="warn" title="Configured dimensions unavailable">
					Only built-in dimensions are available.
				</StatusBanner>
			)}
			{draft.items.map((entry, i) => {
				const open = i === active || !managed;
				const change = (next: Partial<DraftEntry>) =>
					changed({
						items: draft.items.map((item, j) => (i === j ? { ...entry, ...next } : item))
					});
				return (
					// biome-ignore lint/suspicious/noArrayIndexKey: The entry name remains editable.
					<section className={managed ? 'budget-entry' : 'budget-single'} key={i}>
						{managed && (
							<header>
								<button type="button" aria-expanded={open} onClick={() => setActive(open ? -1 : i)}>
									<Wallet size={22} />
									<span>
										<strong>{entry.name || `Entry ${i + 1}`}</strong>
										<small>
											{entry.onBudgetExceeded} ·{' '}
											{entry.limit.amount ? <DisplayLimit entry={entry} /> : 'No limit set'} ·{' '}
											{budgetPeriod(entry)}
										</small>
									</span>
									<ChevronDown size={17} />
								</button>
								{draft.items.length > 1 && (
									<Button
										aria-label="Remove entry"
										icon={<Trash2 size={16} />}
										onClick={() => {
											changed({ items: draft.items.filter((_, j) => i !== j) });
											setActive(Math.min(i, draft.items.length - 2));
										}}
									/>
								)}
							</header>
						)}
						{open && <EntryFields {...{ entry, change, dimensions, managed }} editing={!!row} />}
						{issue?.index === i && (
							<StatusBanner state="bad" title={`Entry ${i + 1}`}>
								{issue.message}
							</StatusBanner>
						)}
					</section>
				);
			})}
			{issue && issue.index === undefined && (
				<StatusBanner state="bad" title="Check the draft">
					{issue.message}
				</StatusBanner>
			)}
			{error}
		</div>
	);
	return managed ? (
		<section className="budget-editor">
			<h2>{title}</h2>
			{form}
			{footer}
		</section>
	) : (
		<Drawer
			open
			title={title}
			size={760}
			onClose={() => {
				if (!save.isPending) close();
			}}
			footer={footer}
		>
			{form}
			<Modal
				open={!!preview}
				title="View diff"
				onCancel={() => setPreview(undefined)}
				footer={null}
			>
				<p>Current</p>
				<pre className="budget-preview">{preview?.before}</pre>
				<p>Proposed</p>
				<pre className="budget-preview">{preview?.after}</pre>
			</Modal>
		</Drawer>
	);
}
