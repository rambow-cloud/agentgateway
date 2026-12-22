import { useQuery } from '@tanstack/react-query';
import { Alert, Button, DatePicker, Input, Space, Table, Tag } from 'antd';
import {
	ArrowLeft,
	Boxes,
	CircleStop,
	GitFork,
	ListTree,
	Play,
	RefreshCw,
	Search
} from 'lucide-react';
import { useState } from 'react';

import { getLog, searchLogs } from '@/api/logsApi';
import { CopyButton } from '@/components/CopyButton';
import { PageHeader, Panel } from '@/components/Primitives';
import { useStickyQueryParam } from '@/drawerRouteState';
import { useRuntimeInfo } from '@/hooks';
import type { LogEntry, TimeRange } from '@/types';
import '@/components/TraceExplorer.css';

const minutes = {
	'1m': 1,
	'5m': 5,
	'15m': 15,
	'30m': 30,
	'1h': 60,
	'6h': 360,
	'24h': 1440,
	'7d': 10080,
	'30d': 43200
};
type Range = keyof typeof minutes | TimeRange;
function windowFor(range: Range) {
	if (typeof range !== 'string') return range;
	const end = Date.now();
	return {
		from: new Date(end - minutes[range] * 60000).toISOString(),
		to: new Date(end).toISOString()
	};
}
function attr(row: LogEntry, name: string) {
	const v = (row.attributes as Record<string, unknown> | undefined)?.[name];
	return typeof v === 'string' ? v : '';
}
function label(r: LogEntry) {
	const path = attr(r, 'url.path');
	return (
		(path
			? [attr(r, 'http.request.method') || attr(r, 'http.method'), path].join(' ').trim()
			: null) ||
		attr(r, 'mcp.method.name') ||
		r.genAi.operationName ||
		r.genAi.requestModel ||
		'Request'
	);
}
const duration = (ms: number) =>
	ms < 1000 ? `${Number(ms.toFixed(2))}ms` : `${Number((ms / 1000).toFixed(3))}s`;
const started = (entry: LogEntry) => new Date(entry.startedAt).toLocaleString();

export function TraceExplorer({ showLogs }: { showLogs: () => void }) {
	const runtime = useRuntimeInfo().data;
	const access = runtime?.ui.features?.logAccess;
	const [trace, setTrace] = useStickyQueryParam('trace');
	const [log, setLog] = useStickyQueryParam('entry');
	const [range, setRange] = useState<Range>('15m');
	const [search, setSearch] = useState('');
	const [filter, setFilter] = useState('');
	const detail = log || trace;
	const scope = [runtime?.user?.subject, runtime?.ui.access, runtime?.ui.governance, access];
	const query = useQuery({
		queryKey: ['spans', ...scope, trace, log, detail ? null : range, detail ? '' : filter],
		queryFn: async () => {
			if (log) {
				const result = await getLog(log);
				return result.log ? [result.log] : [];
			}
			const { logs } = await searchLogs({
				limit: 100,
				includeAttributes: true,
				...(trace
					? { filters: { traceId: trace } }
					: {
							timeRange: windowFor(range),
							...(access?.tracePayloads !== undefined ? { query: filter } : {})
						})
			});
			return logs;
		},
		retry: false,
		gcTime: 0,
		refetchOnWindowFocus: 'always'
	});
	const entries = query.isError ? [] : (query.data ?? []);
	const refresh = (
		<Button
			aria-label="Refresh traces"
			loading={query.isFetching}
			icon={<RefreshCw size={15} />}
			onClick={() => query.refetch()}
		/>
	);
	const error = query.error && <Alert type="error" message={query.error.message} />;
	if (detail)
		return (
			<div className="page-stack">
				<Space wrap>
					<Button
						aria-label="Back to traces"
						shape="circle"
						icon={<ArrowLeft size={16} />}
						onClick={() => (log ? setLog(null) : setTrace(null))}
					/>
					<strong className="trace-id">{detail}</strong>
					{entries.length > 0 && (
						<Tag>
							{duration(
								Math.max(...entries.map(e => Date.parse(e.startedAt) + e.durationMs)) -
									Math.min(...entries.map(e => Date.parse(e.startedAt)))
							)}
						</Tag>
					)}
					<CopyButton value={detail} layout="icon" />
					{refresh}
				</Space>
				{error ??
					(entries.length ? (
						<TraceDetail
							key={detail}
							entries={entries}
							scope={scope}
							fetchPayload={access?.tracePayloads === undefined}
						/>
					) : (
						<Panel>
							{query.isFetching
								? 'Loading trace…'
								: 'No visible spans. Refresh after telemetry arrives.'}
						</Panel>
					))}
			</div>
		);
	const rows = entries.filter(
		r =>
			!filter ||
			access?.tracePayloads !== undefined ||
			[
				r.traceId,
				r.spanId,
				r.id,
				r.genAi.requestModel,
				attr(r, 'route'),
				attr(r, 'agentgateway.user'),
				label(r)
			]
				.join(' ')
				.toLowerCase()
				.includes(filter.toLowerCase())
	);
	const open = (r: LogEntry) => (r.traceId ? setTrace(r.traceId) : setLog(r.id));
	return (
		<div className="page-stack">
			<PageHeader title="Tracing" actions={<Button onClick={showLogs}>Request logs</Button>} />
			<div className="trace-controls">
				<Input
					type="search"
					placeholder="Search spans..."
					aria-label="Search spans"
					prefix={<Search size={15} />}
					allowClear
					value={search}
					maxLength={256}
					onChange={e => {
						setSearch(e.target.value);
						if (!e.target.value) setFilter('');
					}}
					onPressEnter={() => setFilter(search.trim())}
				/>
				<div className="trace-periods">
					{(Object.keys(minutes) as (keyof typeof minutes)[]).map(k => (
						<button key={k} type="button" aria-pressed={k === range} onClick={() => setRange(k)}>
							{k}
						</button>
					))}
					<button
						type="button"
						aria-pressed={typeof range === 'object'}
						onClick={() => setRange(windowFor(range))}
					>
						Custom
					</button>
				</div>
				{typeof range === 'object' && (
					<DatePicker.RangePicker
						showTime
						allowClear={false}
						onChange={dates => {
							if (dates?.[0] && dates[1])
								setRange({ from: dates[0].toISOString(), to: dates[1].toISOString() });
						}}
					/>
				)}
				{refresh}
			</div>
			{error}
			{entries.length === 100 && (
				<Alert
					type="info"
					message="Showing up to 100 recent spans. Narrow the time range to see more."
				/>
			)}
			<Table<LogEntry>
				rowKey="id"
				size="small"
				className="trace-list"
				scroll={{ x: 1080 }}
				dataSource={rows}
				loading={query.isLoading}
				onRow={r => ({ onClick: () => open(r) })}
				pagination={{
					pageSize: 20,
					showSizeChanger: false,
					showTotal: n => `Total ${n}${n === 1 ? ' item' : ' items'}`
				}}
				columns={[
					{
						title: 'Trace ID',
						ellipsis: true,
						width: 165,
						render: (_, r) => (
							<button type="button" className="span-id" title={r.traceId || r.id}>
								{r.traceId || r.id}
							</button>
						)
					},
					{ title: 'Name', ellipsis: true, render: (_, r) => label(r) },
					{
						title: 'User ID',
						ellipsis: true,
						render: (_, r) => attr(r, 'agentgateway.user') || attr(r, 'jwt.sub') || <Tag>N/A</Tag>
					},
					{ title: 'Start Time', width: 186, render: (_, r) => started(r) },
					{ title: 'Duration', render: (_, r) => duration(r.durationMs) },
					{
						title: 'MCP/LLM Payload',
						width: 141,
						render: (_, r) => (
							<Tag>
								{access?.tracePayloads === false
									? 'Restricted'
									: r.hasPayload || attr(r, 'mcp.tool.arguments')
										? 'Available'
										: 'Empty'}
							</Tag>
						)
					},
					{ title: 'Route', ellipsis: true, render: (_, r) => attr(r, 'route') || '—' },
					{ title: 'Input Tokens', width: 99, render: (_, r) => r.usage.inputTokens ?? '—' },
					{ title: 'Output Tokens', width: 110, render: (_, r) => r.usage.outputTokens ?? '—' }
				]}
			/>
		</div>
	);
}

function TraceDetail({
	entries,
	scope,
	fetchPayload
}: {
	entries: LogEntry[];
	scope: unknown[];
	fetchPayload: boolean;
}) {
	const ordered = [...entries].sort((a, b) => Date.parse(a.startedAt) - Date.parse(b.startedAt));
	const [selected, select] = useState('');

	const ids = new Set(entries.map(r => r.spanId).filter(Boolean));
	const roots = ordered.filter(r => !ids.has(r.parentSpanId));
	const active = ordered.find(r => r.id === selected) ?? roots[0] ?? ordered[0];
	const payload = useQuery({
		queryKey: ['span-payload', ...scope, active.id],
		enabled: fetchPayload && active.hasPayload && !active.payload,
		queryFn: async () => (await getLog(active.id)).log?.payload ?? null,
		retry: false,
		gcTime: 0
	});
	function tree(flow: boolean) {
		const visited = new Set<string>();
		function node(r: LogEntry): React.ReactNode {
			if (visited.has(r.id)) return null;
			visited.add(r.id);
			const children = r.spanId
				? ordered.filter(c => c.parentSpanId === r.spanId && !visited.has(c.id))
				: [];
			return (
				<li key={r.id}>
					<button type="button" aria-pressed={active.id === r.id} onClick={() => select(r.id)}>
						<Boxes size={15} />
						<span>
							{label(r)}
							{flow && r.genAi.requestModel && <small>LLM</small>}
						</span>
						{!flow && <small>{duration(r.durationMs)}</small>}
					</button>
					{children.length > 0 && <ul>{children.map(node)}</ul>}
				</li>
			);
		}
		// Missing parents are roots. Render disconnected cycles once.
		return (
			<ul>
				{roots.map(node)}
				{ordered.filter(r => !visited.has(r.id)).map(node)}
			</ul>
		);
	}
	return (
		<>
			{entries.length === 100 && (
				<Alert type="info" message="Only the latest 100 spans are shown." />
			)}
			<div className="trace-detail">
				<section>
					<h3>
						<GitFork />
						Execution Flow
					</h3>
					<div className="trace-flow">
						<div>
							<span>
								<Play size={14} /> Start
							</span>
							{tree(true)}
							<span>
								<CircleStop size={14} /> End
							</span>
						</div>
					</div>
				</section>
				<section>
					<h3>
						<ListTree />
						Trace Tree
					</h3>
					{tree(false)}
				</section>
				<section>
					<h3>
						<GitFork />
						Span Details
					</h3>
					<div className="trace-props">
						<strong>{label(active)}</strong>
						<div>Service: {attr(active, 'service.name') || '—'}</div>
						<div>Start: {started(active)}</div>
						<div>Duration: {duration(active.durationMs)}</div>
						<div>Status: {active.httpStatus ?? active.error ?? 'Unset'}</div>
						<strong>Span Attributes</strong>
						<div>span.id: {active.spanId || '—'}</div>
						<div>trace.id: {active.traceId || '—'}</div>
						{payload.isError && <Alert type="error" message="Could not load span payload." />}
						{Object.entries({
							...(active.attributes as object),
							...(active.payload ?? (payload.isSuccess ? payload.data : null))
						}).map(([k, v]) => (
							<div key={k}>
								{k}: {typeof v === 'object' ? <pre>{JSON.stringify(v, null, 2)}</pre> : String(v)}
							</div>
						))}
					</div>
				</section>
			</div>
		</>
	);
}
