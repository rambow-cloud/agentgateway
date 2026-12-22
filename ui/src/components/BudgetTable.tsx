import { useQuery } from '@tanstack/react-query';
import { Button, Input, Table, Tag, Tooltip } from 'antd';
import {
	Check,
	Pencil,
	Plus,
	RefreshCw,
	Search,
	Trash2,
	TriangleAlert,
	Wallet
} from 'lucide-react';
import { useEffect, useState } from 'react';

import { getBudgetNamespaces } from '@/api/budgetsApi';
import {
	type BudgetEntry,
	type BudgetFilter,
	type BudgetRow,
	budgetPeriod,
	budgetState,
	currentUsage,
	entries,
	filterBudgets,
	scope,
	stillEditable
} from '@/budgetRows';
import { type BudgetAction, BudgetEditor } from '@/components/BudgetEditor';
import { BudgetWindow } from '@/components/BudgetWindow';
import { DisplayLimit } from '@/components/CostCurrency';
import { StatusBanner } from '@/components/Primitives';
import { useConfigResourcesByKind, useRuntimeInfo } from '@/hooks';
import '@/components/BudgetTable.css';

function Usage({ row }: { row: BudgetRow }) {
	if (row.enforced === 'False') return '—';
	return (
		<div className="budget-usage">
			{entries(row).map(entry => {
				const usage = currentUsage(row, entry);
				if (!usage)
					return (
						<span key={entry.name} className="budget-muted">
							Usage unavailable
						</span>
					);
				const ratio = Number(usage.used) / Number(entry.limit.amount);
				const label = `${entry.name} · ${usage.used} / ${entry.limit.amount} ${entry.limit.unit}`;
				return (
					<progress
						key={entry.name}
						aria-label={label}
						title={label}
						max={1}
						value={Math.min(1, ratio)}
						className={usage.exceeded ? 'exceeded' : ''}
					/>
				);
			})}
		</div>
	);
}

function Measurement({ row, entry }: { row: BudgetRow; entry: BudgetEntry }) {
	const usage = currentUsage(row, entry);
	if (!usage)
		return row.enforced !== 'False' && entry.window ? <BudgetWindow window={entry.window} /> : null;
	const amount = (value: string) => (
		<DisplayLimit entry={{ ...entry, limit: { ...entry.limit, amount: value } }} />
	);
	return (
		<div className="budget-usage">
			<span>
				Used {amount(usage.used)} · Remaining {amount(usage.remaining)}
			</span>
			{usage.subjects && Object.values(entry.subject ?? {}).includes('*') && (
				<span>
					{usage.subjects === 1
						? '1 subject observed'
						: `Highest usage across ${usage.subjects} subjects`}
				</span>
			)}
			{usage.end !== null && <span>Resets {new Date(usage.end).toLocaleString()}</span>}
			<span className="budget-muted">Last updated {new Date(usage.observed).toLocaleString()}</span>
		</div>
	);
}

function Enforcement({ row }: { row: BudgetRow }) {
	if (row.enforced === 'True') return <Tag color="success">Enforced</Tag>;
	if (row.enforced !== 'False') return '—';
	return (
		<Tooltip title={reasonText(row.reason) ?? row.reason}>
			<Tag color="warning">Not enforced</Tag>
		</Tooltip>
	);
}

function reasonText(reason: string | undefined) {
	switch (reason) {
		case 'NotReferenced':
			return 'No budget enforcement policy selects this budget.';
		case 'DimensionsConfigNotFound':
			return 'The budget dimensions ConfigMap is missing.';
		case 'DimensionsConfigInvalid':
			return 'The budget dimensions ConfigMap could not be parsed.';
		case 'InvalidDimensionExpression':
			return 'Check the dimension expressions in the gateway configuration.';
		case 'EnforcementUnavailable':
			return 'Check the entry warnings and budget dimensions.';
		case 'UnsupportedUnresolvedSubjectAction':
			return 'Blocking an unresolved subject requires the PostgreSQL backend.';
	}
}

function Details({ row }: { row: BudgetRow }) {
	return (
		<div className="budget-details">
			{row.enforced === 'False' && (
				<p>
					{row.reason} {reasonText(row.reason)}
				</p>
			)}
			{entries(row).map(entry => (
				<div key={entry.name}>
					<strong>{entry.name}</strong>
					{row.entryWarnings &&
						Object.hasOwn(row.entryWarnings, entry.name) &&
						row.entryWarnings[entry.name].map(text => (
							<Tag color="warning" key={text}>
								{text}
							</Tag>
						))}
					<span>
						{Object.keys(entry.subject ?? {}).length
							? Object.entries(entry.subject ?? {}).map(([key, value]) => (
									<Tag key={key}>
										{key} = {value}
									</Tag>
								))
							: 'All requests'}
					</span>
					<span>
						<DisplayLimit entry={entry} /> · {budgetPeriod(entry)}
					</span>
					<Measurement row={row} entry={entry} />
					<Tag>{entry.onBudgetExceeded}</Tag>
				</div>
			))}
		</div>
	);
}

export function BudgetTable() {
	const runtime = useRuntimeInfo({ watchAccess: true }).data;
	const accessKey = JSON.stringify([
		runtime?.user?.subject,
		runtime?.ui.access,
		runtime?.ui.governance,
		runtime?.ui.features
	]);
	return <BudgetList key={accessKey} accessKey={accessKey} />;
}

function BudgetList({ accessKey }: { accessKey: string }) {
	const runtime = useRuntimeInfo().data;
	const features = runtime?.ui.features;
	const managed = runtime?.ui.gatewayMode === 'managed';
	const writable = features?.costManagementWrites === true;
	const databaseRequired = !managed && features?.budgetDatabase === false;
	const namespaces = useQuery({
		queryKey: ['budgetNamespaces', accessKey],
		queryFn: getBudgetNamespaces,
		enabled: managed && writable,
		retry: false,
		gcTime: 0,
		refetchInterval: 15000
	});
	const [action, setAction] = useState<BudgetAction>();
	const [filter, setFilter] = useState<BudgetFilter>('all');
	const [search, setSearch] = useState('');
	const query = useConfigResourcesByKind('llm.budget', { watch: true });
	// Drop expired values at the boundary, even if the next poll is slow.
	const [boundary, setBoundary] = useState(0);
	useEffect(() => {
		const now = Date.now();
		let next = Infinity;
		for (const row of query.data?.resources ?? []) {
			for (const entry of entries(row)) {
				const end = currentUsage(row, entry)?.end;
				if (end && end > Math.max(now, boundary)) next = Math.min(next, end);
			}
		}
		if (next - now > 2147483647) return;
		const timer = setTimeout(() => setBoundary(next), next - now);
		return () => clearTimeout(timer);
	}, [query.data, boundary]);
	// Keep the original version during polling but discard drafts after revocation.
	const revoked = action?.row && !stillEditable(action.row, query.data?.resources ?? []);
	useEffect(() => {
		if (revoked) setAction(undefined);
	}, [revoked]);
	if (query.forbidden)
		return (
			<StatusBanner state="info" title="Access unavailable">
				You do not have permission to view budgets.
			</StatusBanner>
		);
	if (query.error)
		return (
			<StatusBanner
				state="bad"
				title="Could not load budgets"
				action={
					<Button
						onClick={() => {
							void query.refetch();
							if (managed && writable) void namespaces.refetch();
						}}
					>
						Retry
					</Button>
				}
			>
				Check your connection or contact your administrator.
			</StatusBanner>
		);
	if (!query.data) return <StatusBanner state="loading" title="Loading budgets" />;
	const rows = query.data.resources;
	const options = namespaces.data;
	const create = writable && (!managed || (!!options?.namespaces.length && !namespaces.isError));
	const editor =
		action && !revoked && (!managed || options) ? (
			<BudgetEditor
				{...{ action, options, accessKey }}
				canReadDimensions={!!features?.dimensions}
				close={() => setAction(undefined)}
			/>
		) : null;
	if (managed && editor && !action?.remove) return editor;
	const known = rows.filter(row => ['within', 'exceeded'].includes(budgetState(row)));
	const exceeded = known.filter(row => budgetState(row) === 'exceeded').length;
	const cards = [
		['all', rows.length, rows.length === 1 ? 'Budget' : 'Budgets', Wallet],
		['within', known.length - exceeded, 'Within budget', Check],
		['exceeded', exceeded, 'Exceeding budget', TriangleAlert]
	] as const;
	const filtered = filterBudgets(rows, filter, search);
	return (
		<section className="budget-panel" aria-label="Budgets">
			{editor}
			<header>
				<div style={{ flex: 1 }}>
					<h2>Budgets</h2>
					<p>
						{managed
							? 'Spend and token limits selected by active gateway budget-enforcement policies.'
							: 'Spend and token limits for gateway requests.'}
					</p>
				</div>
				<Button
					shape="circle"
					aria-label="Refresh budgets"
					loading={query.isFetching}
					icon={<RefreshCw size={16} />}
					onClick={() => {
						void query.refetch();
						if (managed && writable) void namespaces.refetch();
					}}
				/>
			</header>
			{databaseRequired && (
				<StatusBanner state="info" title="Database required">
					Set config.database to create budgets and track usage.
				</StatusBanner>
			)}
			{(options?.partial || namespaces.isError) && (
				<StatusBanner state="warn" title="Budget discovery incomplete">
					Some namespace or policy information could not be read. Refresh to retry.
				</StatusBanner>
			)}
			{query.data.partial && (
				<StatusBanner state="warn" title="Partial results">
					Some namespaces could not be read.
				</StatusBanner>
			)}
			{query.data.usageUnavailable && (
				<StatusBanner state="warn" title="Usage unavailable">
					Could not load usage. Refresh to retry.
				</StatusBanner>
			)}
			<div className="budget-controls">
				{cards.map(([key, count, label, Icon]) => (
					<button
						key={key}
						type="button"
						className={`budget-card ${key}`}
						aria-pressed={filter === key}
						onClick={() => setFilter(filter === key ? 'all' : key)}
					>
						<Icon size={30} />
						<strong>{count}</strong>
						<span>{label}</span>
					</button>
				))}
				{(create || databaseRequired) && (
					<Button
						type="primary"
						disabled={!create}
						icon={<Plus size={16} />}
						onClick={() => setAction({})}
					>
						{managed ? 'Create Budget' : 'New budget'}
					</Button>
				)}
			</div>
			{known.length < rows.length && (
				<p className="budget-muted">
					Only enforced budgets with usage data are counted as within or exceeding budget.
				</p>
			)}
			<Input
				className="budget-search"
				aria-label="Search budgets"
				placeholder="Search budgets..."
				prefix={<Search size={17} />}
				allowClear
				value={search}
				onChange={e => setSearch(e.target.value)}
			/>
			<Table<BudgetRow>
				rowKey={row => JSON.stringify([row.cluster, row.namespace, row.id])}
				dataSource={filtered}
				pagination={{ hideOnSinglePage: true, pageSize: 20 }}
				scroll={{ x: 750 }}
				locale={{
					emptyText: rows.length
						? 'No matching budgets'
						: query.data.partial
							? 'No budgets in available namespaces'
							: 'No budgets visible'
				}}
				expandable={{ expandedRowRender: row => <Details row={row} />, expandRowByClick: true }}
				columns={[
					{
						title: 'Name',
						dataIndex: 'id',
						sorter: (a, b) => a.id.localeCompare(b.id),
						render: (_, row) => (
							<>
								{row.id} {row.partial && <Tag>Partial</Tag>}
								{row.partiallyValid && <Tag color="warning">PartiallyValid</Tag>}
							</>
						)
					},
					{
						title: 'Scope',
						sorter: (a, b) => scope(a).localeCompare(scope(b)),
						render: (_, row) => scope(row)
					},
					{ title: '# Entries', width: 96, render: (_, row) => entries(row).length },
					{
						title: 'Summary',
						render: (_, row) => {
							const [first, ...rest] = entries(row);
							return (
								first && (
									<>
										<DisplayLimit entry={first} /> / {budgetPeriod(first)} ·{' '}
										{first.onBudgetExceeded.toUpperCase()}
										{rest.length > 0 && ` (+${rest.length} more)`}
									</>
								)
							);
						}
					},
					{ title: 'Status', hidden: !managed, render: (_, row) => <Enforcement row={row} /> },
					{ title: 'Usage', width: 146, render: (_, row) => <Usage row={row} /> },
					{
						title: 'Actions',
						hidden: !writable,
						render: (_, row) =>
							!row.partial &&
							row.resourceVersion &&
							(!managed || (row.editable && options?.cluster === row.cluster)) ? (
								<div style={{ display: 'flex' }}>
									<Button
										aria-label={`Edit ${row.id}`}
										type="text"
										icon={<Pencil size={15} />}
										onClick={e => {
											e.stopPropagation();
											setAction({ row });
										}}
									/>
									<Button
										aria-label={`Delete ${row.id}`}
										type="text"
										icon={<Trash2 size={15} />}
										onClick={e => {
											e.stopPropagation();
											setAction({ row, remove: true });
										}}
									/>
								</div>
							) : (
								<span className="budget-muted">Read-only</span>
							)
					}
				]}
			/>
		</section>
	);
}
