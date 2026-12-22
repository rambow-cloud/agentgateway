import { Link } from '@tanstack/react-router';
import { Button, Descriptions, Input, Modal, Space, Table, Tabs, Tag } from 'antd';
import { ArrowLeft, Gamepad2, Search } from 'lucide-react';
import { useState } from 'react';

import type { ConfigResource } from '@/api/configResourcesApi';
import { ButtonLink, JsonBlock, Panel } from '@/components/Primitives';
import type { Range } from '@/components/TracePeriod';
import type { LocalAttachedRoute, LocalGateway } from '@/gateway-config';
import { useConfigResourcesByKind, useRuntimeInfo } from '@/hooks';
import { RouteMetrics, routeKey, useRouteStats } from '@/pages/RouteMetrics';
import { localGateways, localListeners, refersToBackend, resourceKey } from '@/trafficInventory';

type Conditions = Partial<
	Record<
		| 'Accepted'
		| 'ResolvedRefs'
		| 'Programmed'
		| 'AcceptedReason'
		| 'ResolvedRefsReason'
		| 'ProgrammedReason',
		string
	>
>;
type Target = {
	name: string;
	namespace?: string;
	kind?: string;
	group?: string;
	weight?: number;
	port?: number;
};
type Rule = { name?: string; matches: string[]; destinations: Target[] };
type Parent = Target & { sectionName?: string; conditions?: Conditions };
type Traffic = {
	conditions?: Conditions;
	class?: string;
	addresses?: string[];
	listeners?: {
		name: string;
		hostname?: string;
		port?: number;
		protocol: string;
		conditions?: Conditions;
	}[];
	bindAddress?: string;
	port?: number;
	protocol?: string;
	parents?: Parent[];
	gateways?: string[] | string;
	rules?: Rule[];
	hostnames?: string[];
};

function conditions(c?: Conditions) {
	return (
		(['Accepted', 'ResolvedRefs', 'Programmed'] as const)
			.flatMap(k => (c?.[k] ? [`${k} ${c[`${k}Reason`] || c[k]}`] : []))
			.join(' · ') || 'Pending'
	);
}

function state(row: ConfigResource, v: Traffic) {
	if (row.source !== 'managed') return 'Configured';
	if (row.kind === 'traffic.gateway') {
		const c = v.conditions;
		if (c?.Accepted === 'False' || c?.Programmed === 'False') return 'Not ready';
		return c?.Programmed === 'True' && c.Accepted === 'True' ? 'Active' : 'Pending';
	}
	const parents = v.parents ?? [];
	if (!parents.length) return 'Unknown';
	const accepted = parents.filter(p => p.conditions?.Accepted === 'True');
	if (accepted.some(p => p.conditions?.ResolvedRefs === 'False')) return 'Unresolved';
	if (accepted.some(p => p.conditions?.ResolvedRefs !== 'True')) return 'Pending';
	if (accepted.length) return accepted.length < parents.length ? 'Partial' : 'Active';
	return parents.some(p => p.conditions?.Accepted === 'False') ? 'Rejected' : 'Pending';
}

function rules(row: ConfigResource): Rule[] {
	if (row.source === 'managed') return (row.value as Traffic).rules ?? [];
	const v = row.value as LocalAttachedRoute;
	const matches = v.matches?.map(m => {
		const path =
			m.path && m.path !== 'invalid' ? Object.entries(m.path)[0]?.join(': ') : 'PathPrefix: /';
		return [m.method, path].filter(Boolean).join(' ');
	});
	const destinations = (v.backends ?? []).map(b => ({
		name:
			typeof b.backend === 'string'
				? b.backend
				: (b.service as Target | undefined)?.name || 'Inline backend',
		weight: b.weight ?? 1
	}));
	return [
		{
			name: v.ruleName ?? undefined,
			matches: matches?.length ? matches : ['PathPrefix: /'],
			destinations
		}
	];
}

function attached(route: ConfigResource, gateway: ConfigResource) {
	if (route.cluster !== gateway.cluster) return false;
	const v = route.value as Traffic;
	if (route.source === 'managed')
		return v.parents?.some(
			p =>
				p.conditions?.Accepted === 'True' &&
				p.namespace === gateway.namespace &&
				p.name === gateway.id
		);
	return localGateways(v.gateways).some(g => g.split('/')[0] === gateway.id);
}

function label(t: Target, ns?: string) {
	return t.namespace && t.namespace !== ns ? `${t.namespace}/${t.name}` : t.name;
}

export function trafficSummary(row: ConfigResource, routes: ConfigResource[]) {
	const v = row.value as Traffic;
	const gateway = row.kind === 'traffic.gateway';
	const related = gateway ? routes.filter(r => attached(r, row)) : [row];
	const all = related.flatMap(rules);
	const names = Array.from(
		new Set(all.flatMap(r => r.destinations.map(t => label(t, row.namespace))))
	);
	const gateways = row.source === 'managed' ? [v.gateways ?? []].flat() : localGateways(v.gateways);
	return {
		status: state(row, v),
		matches: all.flatMap(r => r.matches).join(', '),
		destinations: names.join(', '),
		associations: gateway
			? related.map(r => label({ name: r.id, namespace: r.namespace }, row.namespace)).join(', ')
			: gateways.join(', ')
	};
}

export function TrafficStatus({ status }: { status: string }) {
	return (
		<Tag color={status === 'Active' ? 'success' : status === 'Configured' ? 'default' : 'warning'}>
			{status}
		</Tag>
	);
}

export function InventoryJSON({ row }: { row: ConfigResource }) {
	const [json, showJson] = useState(false);
	if (row.source !== 'managed') return null;
	return (
		<>
			<Button onClick={() => showJson(true)}>View JSON</Button>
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
		</>
	);
}

function relatedRows(resources: ConfigResource[], collection: 'gateways' | 'destinations') {
	return (
		<Table
			rowKey={resourceKey}
			dataSource={resources}
			pagination={false}
			columns={[
				{
					title: 'Name',
					render: (_, r) => (
						<Link
							to="/inventory/$collection"
							params={{ collection }}
							search={{ resource: resourceKey(r) }}
						>
							{r.id}
						</Link>
					)
				},
				{ title: 'Namespace', render: (_, r) => r.namespace || '—' },
				{ title: 'Cluster', render: (_, r) => r.cluster || '—' },
				...(collection === 'destinations'
					? []
					: [
							{
								title: 'Status',
								render: (_: unknown, r: ConfigResource) => (
									<TrafficStatus status={state(r, r.value as Traffic)} />
								)
							}
						])
			]}
		/>
	);
}

export function RelatedRoutes({
	links,
	metrics
}: {
	links: ConfigResource[];
	metrics: ReturnType<typeof useRouteStats>['metrics'];
}) {
	const [search, setSearch] = useState('');
	const display = links
		.map(r => {
			const parents = (r.value as Traffic).parents;
			return {
				route: r,
				...trafficSummary(r, []),
				reason: parents?.find(p => p.conditions?.ResolvedRefsReason)?.conditions
					?.ResolvedRefsReason,
				p95: metrics?.data[routeKey(r)]?.p95Ms
			};
		})
		.filter(v =>
			[
				v.route.id,
				v.route.namespace,
				v.route.cluster,
				v.associations,
				v.matches,
				v.destinations,
				v.status
			]
				.join(' ')
				.toLowerCase()
				.includes(search.toLowerCase())
		);
	return (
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
	);
}

export function chatRouteId(row: ConfigResource, path: string) {
	return row.uid && row.resourceVersion
		? [row.uid, row.resourceVersion, path].join(':')
		: undefined;
}

export function mcpRouteId(route: ConfigResource, backend: ConfigResource) {
	if (
		!route.mcpPath ||
		!route.uid ||
		!route.resourceVersion ||
		!backend.uid ||
		!backend.resourceVersion ||
		backend.resourceKind !== 'EnterpriseAgentgatewayBackend' ||
		!['entMcp', 'mcp'].includes((backend.value as { type?: string }).type ?? '')
	)
		return;
	const entries = rules(route);
	if (
		entries.length === 1 &&
		entries[0].destinations.length === 1 &&
		entries[0].matches.length === 1 &&
		destinationRoutes(backend, [route]).length
	)
		return [route.uid, route.resourceVersion, backend.uid, backend.resourceVersion].join(':');
}
export function destinationRoutes(
	destination: ConfigResource,
	routes: ConfigResource[],
	includeInactive = false
) {
	if (destination.source !== 'managed') {
		if (destination.resourceKind !== 'Backend') return [];
		return routes.filter(
			row =>
				row.source !== 'managed' &&
				(row.value as LocalAttachedRoute).backends?.some(b =>
					refersToBackend(b.backend, destination.id)
				)
		);
	}
	return routes.filter(
		row =>
			row.cluster === destination.cluster &&
			(includeInactive || state(row, row.value as Traffic) === 'Active') &&
			rules(row).some(rule =>
				rule.destinations.some(
					t =>
						t.name === destination.id &&
						destination.namespace === t.namespace &&
						t.kind === destination.resourceKind &&
						t.group ===
							(destination.apiVersion?.includes('/') ? destination.apiVersion.split('/')[0] : '')
				)
			)
	);
}

export function TrafficDetails({ row, back }: { row: ConfigResource; back: () => void }) {
	const gateway = row.kind === 'traffic.gateway';
	const related = useConfigResourcesByKind(gateway ? 'traffic.route' : 'traffic.gateway', {
		watch: true
	});
	const backends = useConfigResourcesByKind('llm.provider', {
		enabled: !gateway,
		watch: true,
		view: 'destinations'
	});
	const v = row.value as Traffic;
	const peers = (related.data?.resources ?? []).filter(peer =>
		gateway ? attached(peer, row) : attached(row, peer)
	);
	const features = useRuntimeInfo().data?.ui.features;
	const canTest =
		!gateway &&
		features?.playgroundRoutes &&
		features.playground &&
		(!row.mcpPath || (backends.isSuccess && !backends.forbidden && !backends.data.partial));
	const mcp =
		canTest && row.mcpPath
			? backends.data?.resources.map(b => mcpRouteId(row, b)).find(Boolean)
			: undefined;
	const chat =
		canTest && !mcp && row.playgroundPaths?.length === 1
			? chatRouteId(row, row.playgroundPaths[0])
			: undefined;
	const entries = gateway ? [] : rules(row);
	const destinations = (backends.data?.resources ?? []).filter(
		r => destinationRoutes(r, [row]).length
	);
	const listeners: Traffic['listeners'] =
		row.source === 'managed'
			? (v.listeners ?? [])
			: localListeners(row.id, row.value as LocalGateway);
	const [range, setRange] = useState<Range>('5m');
	const routeNames = gateway
		? related.isSuccess && !related.forbidden && !related.data?.partial
			? peers
					.filter(r => state(r, r.value as Traffic) === 'Active')
					.map(routeKey)
					.sort()
			: []
		: [routeKey(row)];
	const query = useRouteStats(
		row.cluster,
		state(row, v) === 'Active' ? routeNames : [],
		range,
		true,
		gateway ? routeKey(row) : undefined
	);
	const linkTab = gateway ? 'routes' : 'gateways';
	const links = {
		key: linkTab,
		label: gateway ? 'Routes' : 'Gateways',
		children: related.forbidden ? (
			'Restricted'
		) : related.error ? (
			'Unavailable'
		) : gateway ? (
			<RelatedRoutes links={peers} metrics={query.metrics} />
		) : (
			relatedRows(peers, 'gateways')
		)
	};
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
					<TrafficStatus status={state(row, v)} />
					{row.namespace && <Tag>{row.namespace}</Tag>}
					{row.cluster && <Tag>{row.cluster}</Tag>}
				</Space>
				<Space>
					<InventoryJSON row={row} />
					{(mcp || chat) && (
						<ButtonLink icon={<Gamepad2 size={16} />} to="/llm/playground" search={{ mcp, chat }}>
							Playground
						</ButtonLink>
					)}
				</Space>
			</div>
			<RouteMetrics query={query} range={range} setRange={setRange} />
			<Panel>
				<Descriptions column={{ xs: 1, sm: 2 }}>
					{gateway && <Descriptions.Item label="Class">{v.class || 'Local'}</Descriptions.Item>}
					{gateway && (
						<Descriptions.Item label="Addresses">
							{v.addresses?.join(', ') || v.bindAddress || 'Unassigned'}
						</Descriptions.Item>
					)}
					{!gateway && (
						<Descriptions.Item label="Hostnames">
							{v.hostnames?.join(', ') || 'All hosts'}
						</Descriptions.Item>
					)}
					{gateway && v.conditions && (
						<Descriptions.Item label="Conditions">{conditions(v.conditions)}</Descriptions.Item>
					)}
					{v.parents?.map(p => (
						<Descriptions.Item
							key={JSON.stringify([p.namespace, p.name, p.sectionName, p.port])}
							label={label(p, row.namespace) + (p.sectionName ? ` / ${p.sectionName}` : '')}
						>
							{conditions(p.conditions)}
						</Descriptions.Item>
					))}
				</Descriptions>
			</Panel>
			<Tabs
				items={
					gateway
						? [
								links,
								{
									key: 'listeners',
									label: 'Listeners',
									children: (
										<Table
											rowKey="name"
											dataSource={listeners}
											pagination={false}
											columns={[
												{ title: 'Name', dataIndex: 'name' },
												{ title: 'Protocol', dataIndex: 'protocol' },
												{ title: 'Port', dataIndex: 'port' },
												{ title: 'Hostname', render: (_, l) => l.hostname || '*' },
												{
													title: 'Conditions',
													render: (_, l) =>
														row.source === 'managed' ? conditions(l.conditions) : 'Configured'
												}
											]}
										/>
									)
								}
							]
						: [
								links,
								{
									key: 'destinations',
									label: 'Destinations',
									children: backends.forbidden
										? 'Restricted'
										: backends.error
											? 'Unavailable'
											: relatedRows(destinations, 'destinations')
								},
								{
									key: 'rules',
									label: 'Rules',
									children: (
										<Table
											rowKey="index"
											dataSource={entries.map((r, index) => ({ ...r, index }))}
											pagination={false}
											columns={[
												{ title: 'Rule', render: (_, r) => r.name || r.index + 1 },
												{ title: 'Match', render: (_, r) => r.matches.join(', ') },
												{
													title: 'Destinations',
													render: (_, r) =>
														r.destinations.map(d => (
															<Tag key={JSON.stringify(d)}>
																{label(d, row.namespace)}
																{d.port ? `:${d.port}` : ''} · Weight {d.weight}
															</Tag>
														))
												}
											]}
										/>
									)
								}
							]
				}
			/>
		</div>
	);
}
