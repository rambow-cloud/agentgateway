import { useQuery } from '@tanstack/react-query';
import { Link } from '@tanstack/react-router';
import { Button, Input, Modal, Space, Table, Tabs, Tag } from 'antd';
import { ArrowLeft, RefreshCw, Search } from 'lucide-react';
import { useState } from 'react';

import { requestJson } from '@/api/base';
import type { ConfigResource } from '@/api/configResourcesApi';
import { JsonBlock, Panel } from '@/components/Primitives';
import { type Range, TracePeriod, windowFor } from '@/components/TracePeriod';
import { useRuntimeInfo } from '@/hooks';
import { destinationSummary, TargetDetails } from '@/pages/ResourceTargets';
import { destinationRoutes, TrafficStatus, trafficSummary } from '@/pages/TrafficInventory';
import { resourceKey } from '@/trafficInventory';

type Stats = Record<string, { requests: number; errors: number; p95Ms: number }>;
const routeKey = (r: ConfigResource) => `${r.namespace}/${r.id}`;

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
	const runtime = useRuntimeInfo().data;
	const [search, setSearch] = useState('');
	const [json, showJson] = useState(false);
	const [range, setRange] = useState<Range>('5m');
	const [type, status] = destinationSummary(row, routes);
	const links = destinationRoutes(row, routes, true);
	const active = destinationRoutes(row, routes);
	const names = active.map(routeKey).sort();
	const enabled =
		!!runtime?.ui.features?.telemetry &&
		row.source === 'managed' &&
		!unavailable &&
		names.length > 0 &&
		names.length <= 200;
	const stats = useQuery({
		queryKey: [
			'routeStats',
			runtime?.user?.subject,
			runtime?.ui.governance,
			row.cluster,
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
				body: JSON.stringify({ ...time, routes: names })
			});
			return { data, seconds: (Date.parse(time.to) - Date.parse(time.from)) / 1000 };
		}
	});
	const metrics = enabled && stats.isSuccess ? stats.data : undefined;
	const reported = Object.values(metrics?.data ?? {});
	const total = reported.reduce((n, v) => n + v.requests, 0);
	const errors = reported.reduce((n, v) => n + v.errors, 0);
	const summary = [
		['Requests per Second', metrics && total ? (total / metrics.seconds).toPrecision(3) : '—'],
		['Error Rate', total ? `${((errors * 100) / total).toFixed(1)}%` : '—'],
		['Routes', unavailable ? '—' : String(active.length)]
	];
	const display = links
		.map(r => {
			const parents = (r.value as { parents?: { conditions?: { ResolvedRefsReason?: string } }[] })
				.parents;
			return {
				route: r,
				...trafficSummary(r, []),
				reason: parents?.find(p => p.conditions?.ResolvedRefsReason)?.conditions
					?.ResolvedRefsReason,
				p95: metrics?.data[routeKey(r)]?.p95Ms
			};
		})
		.filter(v =>
			[v.route.id, v.route.namespace, v.associations, v.matches]
				.join(' ')
				.toLowerCase()
				.includes(search.toLowerCase())
		);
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
				{row.source === 'managed' && <Button onClick={() => showJson(true)}>View JSON</Button>}
			</div>
			{json && (
				<Modal
					width={720}
					open
					title="Inventory JSON · safe fields"
					footer={null}
					onCancel={() => showJson(false)}
				>
					<JsonBlock value={row} />
				</Modal>
			)}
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
								: 'No route statistics available.'}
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
						children: (
							<div className="page-stack">
								<Input
									aria-label="Search routes"
									style={{ maxWidth: 300 }}
									prefix={<Search size={15} />}
									placeholder="Search routes..."
									value={search}
									onChange={e => setSearch(e.target.value)}
									allowClear
								/>
								<Table
									size="small"
									scroll={{ x: 970 }}
									pagination={{ hideOnSinglePage: true }}
									dataSource={display}
									rowKey={v => resourceKey(v.route)}
									columns={[
										{
											title: 'Name',
											render: (_, v) => (
												<Link
													to="/inventory/$collection"
													params={{ collection: 'routes' }}
													search={{ resource: resourceKey(v.route) }}
												>
													{v.route.id}
												</Link>
											)
										},
										{ title: 'Namespace', render: (_, v) => v.route.namespace || '—' },
										{ title: 'Cluster', render: (_, v) => v.route.cluster || '—' },
										{
											title: 'Status',
											render: (_, v) => (
												<>
													<TrafficStatus status={v.status} />
													{v.reason}
												</>
											)
										},
										{ title: 'Match', dataIndex: 'matches' },
										{ title: 'Destinations', dataIndex: 'destinations' },
										{ title: 'Gateway', dataIndex: 'associations' },
										{
											title: 'p95',
											render: (_, v) => (v.p95 == null ? '—' : `${v.p95.toFixed(1)} ms`)
										}
									]}
								/>
							</div>
						)
					}
				]}
			/>
		</div>
	);
}
