import { Button, Input, Table, Tag } from 'antd';
import { Check, RefreshCw, Search, TriangleAlert, Wallet } from 'lucide-react';
import { useState } from 'react';

import {
	type BudgetFilter,
	type BudgetRow,
	budgetLimit,
	budgetPeriod,
	budgetState,
	entries,
	filterBudgets,
	scope
} from '@/budgetRows';
import { StatusBanner } from '@/components/Primitives';
import { useConfigResourcesByKind } from '@/hooks';
import '@/components/BudgetTable.css';

function Usage({ row }: { row: BudgetRow }) {
	if (row.enforced === 'False') return <Tag color="warning">{row.reason || 'Not enforced'}</Tag>;
	if (!row.budgetStatus)
		return (
			<span className="budget-muted">
				{row.enforced === 'True' ? 'Enforced · ' : ''}Usage unavailable
			</span>
		);
	const { usage, limit, window } = row.budgetStatus;
	const ratio =
		Number(limit.amount) > 0 ? Number(usage.used) / Number(limit.amount) : Number(usage.exceeded);
	return (
		<div className="budget-usage">
			<progress
				aria-label="Budget usage"
				max={1}
				value={Math.min(1, ratio)}
				className={usage.exceeded ? 'exceeded' : ''}
			/>
			<span>
				{usage.used} / {limit.amount} {limit.unit}
			</span>
			{window.end !== null && (
				<span className="budget-muted">
					{window.expired ? 'Reset' : 'Resets'} {new Date(window.end).toLocaleString()}
				</span>
			)}
		</div>
	);
}

function Details({ row }: { row: BudgetRow }) {
	return (
		<div className="budget-details">
			{entries(row).map(entry => (
				<div key={entry.name}>
					<strong>{entry.name}</strong>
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
						{budgetLimit(entry)} · {budgetPeriod(entry)}
					</span>
					<Tag>{entry.onBudgetExceeded}</Tag>
				</div>
			))}
		</div>
	);
}

export function BudgetTable() {
	const [filter, setFilter] = useState<BudgetFilter>('all');
	const [search, setSearch] = useState('');
	const query = useConfigResourcesByKind('llm.budget', { watch: true });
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
				action={<Button onClick={() => void query.refetch()}>Retry</Button>}
			>
				Check your connection or contact your administrator.
			</StatusBanner>
		);
	if (!query.data) return <StatusBanner state="loading" title="Loading budgets" />;
	const rows = query.data.resources;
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
			<header>
				<div>
					<h2>Budgets</h2>
					<p>Spend and token limits for gateway requests.</p>
				</div>
				<Button
					shape="circle"
					aria-label="Refresh budgets"
					loading={query.isFetching}
					icon={<RefreshCw size={16} />}
					onClick={() => void query.refetch()}
				/>
			</header>
			{query.data.partial && (
				<StatusBanner state="warn" title="Partial results">
					Some namespaces could not be read.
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
										{budgetLimit(first)} / {budgetPeriod(first)} ·{' '}
										{first.onBudgetExceeded.toUpperCase()}
										{rest.length > 0 && ` (+${rest.length} more)`}
									</>
								)
							);
						}
					},
					{ title: 'Usage', render: (_, row) => <Usage row={row} /> }
				]}
			/>
		</section>
	);
}
