import { Link } from '@tanstack/react-router';
import { Button, Descriptions, Space, Table, Tabs, Tag } from 'antd';
import { ArrowLeft } from 'lucide-react';

import type { ConfigResource } from '@/api/configResourcesApi';
import { Panel } from '@/components/Primitives';
import type { LocalAttachedRoute, LocalGateway } from '@/gateway-config';
import { useConfigResourcesByKind } from '@/hooks';
import { RouteMetrics } from '@/pages/RouteMetrics';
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

export function relatedRows(
	resources: ConfigResource[],
	collection: 'routes' | 'gateways' | 'destinations'
) {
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
	const entries = gateway ? [] : rules(row);
	const destinations = (backends.data?.resources ?? []).filter(
		r => destinationRoutes(r, [row]).length
	);
	const listeners: Traffic['listeners'] =
		row.source === 'managed'
			? (v.listeners ?? [])
			: localListeners(row.id, row.value as LocalGateway);
	const linkTab = gateway ? 'routes' : 'gateways';
	const links = {
		key: linkTab,
		label: gateway ? 'Routes' : 'Gateways',
		children: related.forbidden
			? 'Restricted'
			: related.error
				? 'Unavailable'
				: relatedRows(peers, linkTab)
	};
	return (
		<div className="page-stack">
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
			{!gateway && state(row, v) === 'Active' && <RouteMetrics key={resourceKey(row)} row={row} />}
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
