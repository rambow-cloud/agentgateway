import { useQuery } from '@tanstack/react-query';
import { Button, Select, Space, Table, Tag } from 'antd';
import { Download, RefreshCw, X } from 'lucide-react';
import { useContext, useEffect, useMemo, useRef, useState } from 'react';
import {
	Area,
	AreaChart,
	CartesianGrid,
	ResponsiveContainer,
	Tooltip,
	XAxis,
	YAxis
} from 'recharts';

import {
	exportSpendCsv,
	querySpend,
	type SpendDimension,
	type SpendFilters,
	type SpendGroupRow
} from '@/api/spendApi';
import { CurrencyContext } from '@/components/CostCurrency';
import { Panel, StatusBanner } from '@/components/Primitives';
import { fromDollars, type Quote } from '@/currency';
import { downloadText } from '@/download';

type WindowOption = '24h' | '7d' | '30d';

const WINDOW_HOURS: Record<WindowOption, { hours: number; bucketSeconds: number; label: string }> =
	{
		'24h': { hours: 24, bucketSeconds: 3600, label: 'Last 24 hours' },
		'7d': { hours: 24 * 7, bucketSeconds: 86400, label: 'Last 7 days' },
		'30d': { hours: 24 * 30, bucketSeconds: 86400, label: 'Last 30 days' }
	};

const DIMENSIONS: Array<{ value: SpendDimension; label: string }> = [
	{ value: 'provider', label: 'Provider' },
	{ value: 'model', label: 'Model' },
	{ value: 'user', label: 'User' },
	{ value: 'virtualKey', label: 'Virtual Key' },
	{ value: 'route', label: 'Route' },
	{ value: 'namespace', label: 'Namespace' }
];

const DRILL_NEXT: Record<SpendDimension, SpendDimension> = {
	namespace: 'route',
	route: 'user',
	provider: 'model',
	model: 'user',
	user: 'model',
	virtualKey: 'model'
};

const SERIES_COLORS = ['#2563eb', '#0891b2', '#7c3aed', '#d97706', '#059669', '#dc2626'];

function formatMoney(usd: number, quote?: Quote): string {
	const safe = Number.isFinite(usd) && usd >= 0 ? usd : 0;
	const fixed = safe.toFixed(safe >= 1 ? 2 : 6).replace(/(\.\d*?[1-9])0+$/, '$1');
	const normalized = fixed.includes('.') ? fixed.replace(/\.0+$/, '.00') : `${fixed}.00`;
	if (!quote) return `$${normalized}`;
	const converted = fromDollars(safe.toFixed(6), quote);
	return converted ? `${quote.code} ${converted}` : `$${normalized}`;
}

export function SpendView() {
	const quote = useContext(CurrencyContext);
	const [windowOpt, setWindowOpt] = useState<WindowOption>('24h');
	const [groupBy, setGroupBy] = useState<SpendDimension>('provider');
	const [filters, setFilters] = useState<SpendFilters>({});
	const [anchorMs, setAnchorMs] = useState(() => Date.now());
	const [exporting, setExporting] = useState(false);
	const [exportError, setExportError] = useState('');
	const exportAbort = useRef<AbortController | null>(null);
	useEffect(() => {
		return () => {
			exportAbort.current?.abort();
			exportAbort.current = null;
		};
	}, []);

	const request = useMemo(() => {
		const spec = WINDOW_HOURS[windowOpt];
		const to = new Date(anchorMs);
		const from = new Date(anchorMs - spec.hours * 3600 * 1000);
		return {
			timeRange: { from: from.toISOString(), to: to.toISOString() },
			bucketSeconds: spec.bucketSeconds,
			groupBy,
			filters
		};
	}, [windowOpt, groupBy, filters, anchorMs]);

	const query = useQuery({
		queryKey: ['costs', 'spend', request],
		queryFn: ({ signal }) => querySpend(request, signal),
		retry: false,
		gcTime: 0
	});

	const topKeys = useMemo(
		() => (query.data?.groups ?? []).slice(0, 6).map(row => row.key),
		[query.data?.groups]
	);

	const chartData = useMemo(() => {
		if (!query.data) return [];
		return query.data.series.map(bucket => {
			const row: Record<string, string | number> = {
				start: new Date(bucket.start).toLocaleString(undefined, {
					month: 'short',
					day: 'numeric',
					hour: windowOpt === '24h' ? '2-digit' : undefined,
					minute: windowOpt === '24h' ? '2-digit' : undefined
				})
			};
			for (const key of topKeys) {
				row[key] = Number((bucket.byGroup[key] ?? 0).toFixed(6));
			}
			return row;
		});
	}, [query.data, topKeys, windowOpt]);

	const activeFilterEntries = useMemo(() => {
		const entries: Array<{ dim: SpendDimension; value: string }> = [];
		for (const dim of DIMENSIONS.map(d => d.value)) {
			for (const value of filters[dim] ?? []) {
				entries.push({ dim, value });
			}
		}
		return entries;
	}, [filters]);

	function drillDown(row: SpendGroupRow) {
		if (!row.key || row.key === '(unattributed)') return;
		setFilters(prev => {
			const current = prev[groupBy] ?? [];
			if (current.includes(row.key)) return prev;
			return { ...prev, [groupBy]: [...current, row.key] };
		});
		setGroupBy(DRILL_NEXT[groupBy]);
	}

	function removeFilter(dim: SpendDimension, value: string) {
		setFilters(prev => {
			const nextList = (prev[dim] ?? []).filter(item => item !== value);
			const next = { ...prev };
			if (nextList.length) next[dim] = nextList;
			else delete next[dim];
			return next;
		});
	}

	async function handleExport() {
		exportAbort.current?.abort();
		const controller = new AbortController();
		exportAbort.current = controller;
		setExporting(true);
		setExportError('');
		try {
			const csvText = await exportSpendCsv(request, controller.signal);
			if (controller.signal.aborted) return;
			downloadText(`spend-${groupBy}-${windowOpt}.csv`, csvText, 'text/csv;charset=utf-8');
		} catch (err) {
			if (!controller.signal.aborted) {
				setExportError(err instanceof Error ? err.message : 'Spend export failed');
			}
		} finally {
			if (exportAbort.current === controller) {
				exportAbort.current = null;
				setExporting(false);
			}
		}
	}

	return (
		<div className="page-stack">
			<Panel>
				<div className="key-toolbar">
					<Space wrap>
						<Select
							aria-label="Spend time range"
							value={windowOpt}
							style={{ width: 150 }}
							options={Object.entries(WINDOW_HOURS).map(([value, item]) => ({
								value,
								label: item.label
							}))}
							onChange={value => {
								setWindowOpt(value as WindowOption);
								setAnchorMs(Date.now());
							}}
						/>
						<Select
							aria-label="Spend by dimension"
							value={groupBy}
							style={{ width: 160 }}
							options={DIMENSIONS}
							onChange={value => setGroupBy(value as SpendDimension)}
						/>
						<Button
							icon={<RefreshCw size={14} />}
							loading={query.isFetching}
							onClick={() => setAnchorMs(Date.now())}
						>
							Refresh
						</Button>
						{exporting ? (
							<Button
								icon={<X size={14} />}
								onClick={() => {
									exportAbort.current?.abort();
									exportAbort.current = null;
									setExporting(false);
								}}
							>
								Cancel export
							</Button>
						) : (
							<Button
								icon={<Download size={14} />}
								disabled={!query.data?.groups.length}
								onClick={() => void handleExport()}
							>
								Export CSV
							</Button>
						)}
					</Space>
					{query.data?.updatedAt && (
						<span className="muted-copy">
							Source: spans · Updated {new Date(query.data.updatedAt).toLocaleTimeString()}
						</span>
					)}
				</div>

				{activeFilterEntries.length > 0 && (
					<Space wrap style={{ marginTop: 12 }}>
						{activeFilterEntries.map(({ dim, value }) => (
							<Tag key={`${dim}:${value}`} closable onClose={() => removeFilter(dim, value)}>
								{dim} = {value}
							</Tag>
						))}
						<Button size="small" type="link" onClick={() => setFilters({})}>
							Clear filters
						</Button>
					</Space>
				)}

				{exportError && (
					<StatusBanner state="bad" title="Export failed">
						{exportError}
					</StatusBanner>
				)}

				{query.isError ? (
					<StatusBanner state="warn" title="Spend data unavailable">
						{query.error instanceof Error
							? query.error.message
							: 'Telemetry storage is not available for spend aggregation.'}
					</StatusBanner>
				) : query.data ? (
					<>
						<div className="traffic-totals" style={{ marginTop: 16 }}>
							<div>
								<span>Total spend</span>
								<strong title={`$${query.data.totalSpendUsd.toFixed(6)} USD`}>
									{formatMoney(query.data.totalSpendUsd, quote)}
								</strong>
							</div>
							<div>
								<span>Requests</span>
								<strong>{query.data.totalRequests.toLocaleString()}</strong>
							</div>
							<div>
								<span>Total tokens</span>
								<strong>{query.data.totalTokens.toLocaleString()}</strong>
							</div>
							<div>
								<span>Unpriced requests</span>
								<strong>{query.data.unpricedRequests.toLocaleString()}</strong>
							</div>
						</div>

						{query.data.unpricedRequests > 0 && (
							<StatusBanner state="info" title="Estimated spend includes unpriced requests">
								{query.data.unpricedRequests.toLocaleString()} requests did not report a catalog
								cost and are counted as $0.00 in span totals.
							</StatusBanner>
						)}

						<div style={{ marginTop: 20 }}>
							<strong>Spend Over Time by {groupBy}</strong>
							{chartData.length > 0 ? (
								<div style={{ width: '100%', height: 260, marginTop: 8 }}>
									<ResponsiveContainer>
										<AreaChart data={chartData}>
											<CartesianGrid strokeDasharray="3 3" opacity={0.25} />
											<XAxis dataKey="start" />
											<YAxis />
											<Tooltip />
											{topKeys.map((key, idx) => (
												<Area
													key={key}
													type="monotone"
													dataKey={key}
													stackId="spend"
													stroke={SERIES_COLORS[idx % SERIES_COLORS.length]}
													fill={SERIES_COLORS[idx % SERIES_COLORS.length]}
													fillOpacity={0.25}
												/>
											))}
										</AreaChart>
									</ResponsiveContainer>
								</div>
							) : (
								<p className="muted-copy">No priced spans in the selected time window.</p>
							)}
						</div>

						<div style={{ marginTop: 20 }}>
							<strong>Spend by {groupBy}</strong>
							<Table<SpendGroupRow>
								rowKey="key"
								size="small"
								style={{ marginTop: 8 }}
								pagination={{ pageSize: 10, hideOnSinglePage: true }}
								dataSource={query.data.groups}
								locale={{ emptyText: 'No matching spend records in this window.' }}
								columns={[
									{
										title: DIMENSIONS.find(d => d.value === groupBy)?.label ?? groupBy,
										dataIndex: 'key',
										render: (value: string, row: SpendGroupRow) =>
											value === '(unattributed)' ? (
												<span className="muted-copy">{value}</span>
											) : (
												<Button
													type="link"
													size="small"
													style={{ padding: 0 }}
													onClick={() => drillDown(row)}
												>
													{value}
												</Button>
											)
									},
									{
										title: quote ? `Spend (${quote.code})` : 'Spend (USD)',
										dataIndex: 'spendUsd',
										align: 'right',
										render: (v: number) => (
											<span title={`$${v.toFixed(6)} USD`}>{formatMoney(v, quote)}</span>
										)
									},
									{
										title: 'Requests',
										dataIndex: 'requests',
										align: 'right',
										render: (v: number) => v.toLocaleString()
									},
									{
										title: 'Tokens',
										dataIndex: 'totalTokens',
										align: 'right',
										render: (v: number) => v.toLocaleString()
									},
									{
										title: 'Unpriced',
										dataIndex: 'unpricedRequests',
										align: 'right',
										render: (v: number) => v.toLocaleString()
									}
								]}
							/>
						</div>
					</>
				) : (
					<p className="muted-copy" style={{ marginTop: 16 }}>
						Loading spend metrics…
					</p>
				)}
			</Panel>
		</div>
	);
}
