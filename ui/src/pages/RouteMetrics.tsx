import { useQuery } from '@tanstack/react-query';
import { Button } from 'antd';
import { AlignLeft, BarChart2, Clock, RefreshCw, Route, TriangleAlert } from 'lucide-react';
import {
	Area,
	AreaChart,
	CartesianGrid,
	ResponsiveContainer,
	Tooltip,
	XAxis,
	YAxis
} from 'recharts';

import { requestJson } from '@/api/base';
import type { ConfigResource } from '@/api/configResourcesApi';
import { Panel } from '@/components/Primitives';
import { type Range, TracePeriod, windowFor } from '@/components/TracePeriod';
import { useRuntimeInfo } from '@/hooks';

type Counts = { requests: number; errors: number; p95Ms: number };
type Stats = Record<string, Counts & { medianMs?: number; series?: (Counts & { at: number })[] }>;
export const routeKey = (r: ConfigResource) => `${r.namespace}/${r.id}`;

export function useRouteStats(
	cluster: string | undefined,
	names: string[],
	range: Range = '5m',
	series = false,
	gateway?: string
) {
	const runtime = useRuntimeInfo().data;
	const telemetry = runtime?.ui.features?.telemetry;
	const limitReason =
		telemetry && names.length > 200
			? 'Statistics unavailable for more than 200 active routes.'
			: null;
	const enabled = !!telemetry && names.length > 0 && !limitReason;
	const stats = useQuery({
		queryKey: [
			'routeStats',
			runtime?.user?.subject,
			runtime?.ui.governance,
			cluster,
			gateway,
			series,
			names,
			range
		],
		enabled,
		gcTime: 0,
		retry: false,
		refetchOnWindowFocus: 'always',
		queryFn: async ({ signal }) => {
			const time = windowFor(range);
			const data = await requestJson<Stats>('/api/inventory/route-stats', {
				method: 'POST',
				signal,
				headers: { 'Content-Type': 'application/json', 'X-Requested-With': 'agentgateway' },
				body: JSON.stringify({ ...time, routes: names, series, gateway })
			});
			const from = Date.parse(time.from);
			const to = Date.parse(time.to);
			return { data, from, to, seconds: (to - from) / 1000 };
		}
	});
	const metrics = enabled && stats.isSuccess ? stats.data : undefined;
	return { enabled, stats, metrics, gateway, names, limitReason };
}

const charts = [
	['p95Ms', 'Request Duration (p95)', '#f7af31'],
	['errors', 'Errors Over Time', '#ee5252'],
	['requests', 'Requests Over Time', '#aa73fa']
] as const;

export function RouteMetrics({
	query,
	range,
	setRange
}: {
	query: ReturnType<typeof useRouteStats>;
	range: Range;
	setRange: (range: Range) => void;
}) {
	const { enabled, stats, metrics, gateway, names } = query;
	if (!enabled) return query.limitReason && <small>{query.limitReason}</small>;
	const data = metrics?.data[gateway ? 'total' : names[0]];
	const { from = 0, to = 0 } = metrics ?? {};
	// Preserve the query window and leave gaps between nonadjacent samples.
	const step = Math.max(1, Math.ceil((to - from) / 30));
	const points = new Map(data?.series?.map(p => [p.at, p]));
	const timeline = Array.from({ length: Math.ceil((to - from) / step) }, (_, i) => {
		const at = from + i * step;
		return points.get(at) ?? { at };
	});
	const errorRate = [
		TriangleAlert,
		'Error Rate',
		data?.requests ? `${((data.errors * 100) / data.requests).toFixed(1)}%` : null
	] as const;
	const values = gateway
		? ([
				[BarChart2, 'Total Requests', data?.requests],
				errorRate,
				[Route, 'Routes', names.length]
			] as const)
		: ([
				[BarChart2, 'Requests', data?.requests],
				[AlignLeft, 'Median', data?.medianMs != null ? `${data.medianMs.toFixed(1)} ms` : null],
				[Clock, 'p95 Latency', data ? `${data.p95Ms.toFixed(1)} ms` : null],
				errorRate
			] as const);
	return (
		<>
			<div className="key-toolbar">
				<TracePeriod range={range} setRange={setRange} />
				<Button
					aria-label={gateway ? 'Refresh gateway statistics' : 'Refresh route statistics'}
					icon={<RefreshCw size={16} />}
					loading={stats.isFetching}
					onClick={() => void stats.refetch()}
				/>
			</div>
			<div className="route-metrics">
				{values.map(([Icon, label, value]) => (
					<Panel key={label}>
						<div className="route-summary">
							<Icon size={18} />
							<div>
								<small>{label}</small>
								<div>{value ?? '—'}</div>
							</div>
						</div>
					</Panel>
				))}
			</div>
			{data?.series?.length ? (
				<div className="route-metrics">
					{charts.map(([field, title, color]) => (
						<Panel key={field}>
							<strong>{title}</strong>
							<ResponsiveContainer width="100%" height={180}>
								<AreaChart data={timeline} margin={{ top: 14, right: 12 }}>
									<CartesianGrid vertical={false} strokeOpacity={0.2} />
									<YAxis
										width={50}
										tickLine={false}
										axisLine={false}
										fontSize={11}
										allowDecimals={field === 'p95Ms'}
										unit={field === 'p95Ms' ? 'ms' : ''}
									/>
									<XAxis
										dataKey="at"
										type="number"
										domain={[from, to]}
										tickFormatter={v =>
											to - from > 86400000
												? new Date(v).toLocaleDateString()
												: new Date(v).toLocaleTimeString()
										}
										minTickGap={36}
										fontSize={11}
									/>
									<Tooltip
										labelFormatter={v => new Date(Number(v)).toLocaleString()}
										contentStyle={{ background: 'var(--surface)' }}
									/>
									<Area
										name={title}
										dataKey={field}
										unit={field === 'p95Ms' ? ' ms' : undefined}
										stroke={color}
										fill={color}
										fillOpacity={0.08}
										dot={{ r: 1.6 }}
										isAnimationActive={false}
									/>
								</AreaChart>
							</ResponsiveContainer>
						</Panel>
					))}
				</div>
			) : null}
			<small>
				{stats.isError
					? 'Trace storage unavailable.'
					: data
						? gateway
							? 'Traced HTTP requests on this gateway for visible active routes. Errors include 4xx and 5xx.'
							: 'Traced HTTP requests, including earlier routes with the same namespace and name. Errors include 4xx and 5xx.'
						: stats.isFetching
							? 'Loading route statistics…'
							: 'No route statistics available.'}
			</small>
		</>
	);
}
