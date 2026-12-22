import { Table, Tabs, Tag } from 'antd';

import type { ConfigResource } from '@/api/configResourcesApi';
import { destinationRoutes, relatedRows } from '@/pages/TrafficInventory';

type Endpoint = {
	host: string;
	port?: number;
	protocol?: string;
	priority?: number;
	ready?: boolean | null;
};
type Listener = {
	name: string;
	namespace: string;
	kind: string;
	sectionName?: string;
	controller?: string;
	port?: number;
	conditions?: Record<string, string>;
};
type Projected = {
	type?: string;
	partialEndpoints?: boolean;
	endpoints?: Endpoint[];
	conditions?: Record<string, string>;
	parents?: Listener[];
	baseURL?: string;
};

export function destinationSummary(row: ConfigResource, routes: ConfigResource[]) {
	const v = row.value as Projected;
	const endpoints = v.endpoints ?? [];
	const status =
		row.source !== 'managed'
			? 'Configured'
			: row.resourceKind === 'Service'
				? !endpoints.length
					? v.partialEndpoints
						? 'Unknown'
						: 'No endpoints'
					: endpoints.every(e => e.ready === false)
						? 'Not ready'
						: endpoints.some(e => e.ready === true)
							? 'Active'
							: 'Unknown'
				: v.conditions?.ResolvedRefs === 'False'
					? 'Unresolved'
					: v.conditions?.Accepted === 'True'
						? 'Active'
						: v.conditions?.Accepted === 'False'
							? 'Rejected'
							: 'Pending';
	const names = destinationRoutes(row, routes).map(r =>
		r.namespace === row.namespace ? r.id : `${r.namespace}/${r.id}`
	);
	return [
		v.type?.toUpperCase() || 'Provider',
		status,
		names.join(', '),
		...endpoints.map(e => e.host)
	];
}

export function TargetDetails({ row, routes }: { row: ConfigResource; routes: ConfigResource[] }) {
	if (row.source !== 'managed') return null;
	const v = row.value as Projected;
	if (row.kind === 'llm.model') {
		const condition = (l: Listener, key: string) =>
			l.conditions?.[`${key}Reason`] || l.conditions?.[key] || 'Pending';
		return (
			<>
				<p>
					Base URL <code>{v.baseURL || 'Provider default'}</code>
				</p>
				<Table
					rowKey={p =>
						JSON.stringify([p.controller, p.kind, p.namespace, p.name, p.sectionName, p.port])
					}
					dataSource={v.parents ?? []}
					pagination={false}
					scroll={{ x: 660 }}
					columns={[
						{ title: 'Parent', render: (_, p) => `${p.kind} · ${p.namespace}/${p.name}` },
						{ title: 'Listener / rule', render: (_, p) => p.sectionName || p.port || 'All' },
						{ title: 'Accepted', render: (_, p) => condition(p, 'Accepted') },
						{ title: 'ResolvedRefs', render: (_, p) => condition(p, 'ResolvedRefs') }
					]}
				/>
			</>
		);
	}
	if (row.kind !== 'llm.provider') return null;
	return (
		<Tabs
			items={[
				{
					key: 'overview',
					label: 'Overview',
					children: (
						<>
							{v.conditions?.AcceptedReason || v.conditions?.ResolvedRefsReason}
							<Table
								rowKey="index"
								dataSource={(v.endpoints ?? []).map((e, index) => ({ ...e, index }))}
								pagination={false}
								locale={{
									emptyText: v.partialEndpoints
										? 'Endpoint data unavailable'
										: 'No explicit endpoints'
								}}
								columns={[
									{ title: 'Host', dataIndex: 'host' },
									{ title: 'Port', render: (_, e) => e.port ?? '—' },
									{ title: 'Priority', render: (_, e) => e.priority ?? '—' },
									{ title: 'Protocol', render: (_, e) => e.protocol || '—' },
									{
										title: 'Ready',
										render: (_, e) =>
											e.ready == null ? (
												'—'
											) : (
												<Tag color={e.ready ? 'success' : 'warning'}>{e.ready ? 'Yes' : 'No'}</Tag>
											)
									}
								]}
							/>
						</>
					)
				},
				{
					key: 'routes',
					label: 'Routes',
					children: relatedRows(destinationRoutes(row, routes), 'routes')
				}
			]}
		/>
	);
}
