import { Button, Space, Tabs, Tag } from 'antd';
import { ArrowLeft, RefreshCw } from 'lucide-react';
import { useState } from 'react';

import type { ConfigResource } from '@/api/configResourcesApi';
import { Panel } from '@/components/Primitives';
import { type Range, TracePeriod } from '@/components/TracePeriod';
import { destinationSummary, TargetDetails } from '@/pages/ResourceTargets';
import { routeKey, useRouteStats } from '@/pages/RouteMetrics';
import {
	destinationRoutes,
	InventoryJSON,
	RelatedRoutes,
	TrafficStatus
} from '@/pages/TrafficInventory';

export function DestinationDetails({
	row,
	routes,
	unavailable,
	back
}: {
	row: ConfigResource;
	routes: ConfigResource[];
	unavailable: boolean;
	back: () => void;
}) {
	const [range, setRange] = useState<Range>('5m');
	const [type, status] = destinationSummary(row, routes);
	const links = destinationRoutes(row, routes, true);
	const active = destinationRoutes(row, routes);
	const names = active.map(routeKey).sort();
	const { enabled, stats, metrics, limitReason } = useRouteStats(
		row.cluster,
		unavailable || row.source !== 'managed' ? [] : names,
		range
	);
	const reported = Object.values(metrics?.data ?? {});
	const total = reported.reduce((n, v) => n + v.requests, 0);
	const errors = reported.reduce((n, v) => n + v.errors, 0);
	const summary = [
		['Requests per Second', metrics && total ? (total / metrics.seconds).toPrecision(3) : '—'],
		['Error Rate', total ? `${((errors * 100) / total).toFixed(1)}%` : '—'],
		['Routes', unavailable ? '—' : String(active.length)]
	];

	return (
		<div className="page-stack">
			<div className="key-toolbar">
				<Space wrap>
					<Button
						aria-label="Back to list"
						shape="circle"
						icon={<ArrowLeft size={16} />}
						onClick={back}
					/>
					<h2>{row.id}</h2>
					<TrafficStatus status={status} />
					<Tag>{type}</Tag>
					<Tag>{row.resourceKind || row.kind}</Tag>
					{row.namespace && <Tag>{row.namespace}</Tag>}
					{row.cluster && <Tag>{row.cluster}</Tag>}
				</Space>
				<InventoryJSON row={row} />
			</div>
			{enabled && (
				<div className="key-toolbar">
					<TracePeriod range={range} setRange={setRange} />
					<Button
						aria-label="Refresh route statistics"
						icon={<RefreshCw size={16} />}
						loading={stats.isFetching}
						onClick={() => void stats.refetch()}
					/>
				</div>
			)}
			<div
				style={{
					display: 'grid',
					gap: 12,
					gridTemplateColumns: 'repeat(auto-fit, minmax(170px,1fr))'
				}}
			>
				{summary.map(([label, value]) => (
					<Panel key={label}>
						<small>{label}</small>
						<div style={{ fontSize: 22 }}>{value}</div>
					</Panel>
				))}
			</div>
			<small>
				{unavailable
					? 'Route inventory unavailable.'
					: stats.isError && enabled
						? 'Trace storage unavailable.'
						: metrics && total
							? `Traced HTTP requests on ${reported.length} of ${names.length} active routes. Includes all destinations and earlier routes with the same namespace and name. Errors include 4xx and 5xx.`
							: stats.isFetching
								? 'Loading route statistics…'
								: (limitReason ?? 'No route statistics available.')}
			</small>
			<Panel>
				<h3>Overview</h3>
				<TargetDetails row={row} />
			</Panel>
			<Tabs
				items={[
					{
						key: 'routes',
						label: 'Routes',
						children: <RelatedRoutes links={links} metrics={metrics} />
					}
				]}
			/>
		</div>
	);
}
