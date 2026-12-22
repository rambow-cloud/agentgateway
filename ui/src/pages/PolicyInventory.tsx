import { Link } from '@tanstack/react-router';
import { Button, Descriptions, Drawer, Space, Table, Typography } from 'antd';
import { useState } from 'react';

import type { ConfigResource } from '@/api/configResourcesApi';
import { Panel } from '@/components/Primitives';
import { useConfigResourcesByKind } from '@/hooks';
import { TrafficStatus } from '@/pages/TrafficInventory';
import { resourceKey } from '@/trafficInventory';

type Ref = {
	group: string;
	kind: string;
	namespace: string;
	name?: string;
	port?: number;
	sectionName?: string;
	matchLabels?: Record<string, string>;
};
type Ancestor = { ancestorRef: Ref; controllerName: string; conditions: Record<string, string> };
type Policy = {
	spec: {
		targetRefs?: Ref[];
		targetSelectors?: Ref[];
		strategy?: { inheritance?: string };
		frontend?: object;
		traffic?: object;
		backend?: object;
	};
	status: { ancestors: Ancestor[] | null };
};
const layers = ['frontend', 'traffic', 'backend'] as const;
const targets = (p: Policy) => [...(p.spec.targetRefs ?? []), ...(p.spec.targetSelectors ?? [])];
function label(r: Ref) {
	if (r.group === 'agentgateway.dev' && r.name === 'StatusSummary') return 'Attachment summary';
	return [
		r.kind,
		r.name ?? `Selector ${JSON.stringify(r.matchLabels ?? {})}`,
		r.sectionName,
		r.port
	]
		.filter(Boolean)
		.join(' · ');
}
function state({ conditions: c }: Ancestor) {
	if (c.Attached === 'False' && c.AttachedReason === 'Pending') return 'Not attached';
	if (c.Accepted === 'False' || c.Attached === 'False' || c.ResolvedRefs === 'False')
		return 'Rejected';
	if (c.AcceptedReason === 'PartiallyValid') return 'Partial';
	return c.Accepted === 'True' && (!c.Attached || c.Attached === 'True') ? 'Active' : 'Pending';
}
export function policySummary(row: ConfigResource) {
	const p = row.value as Policy;
	const states = new Set(
		p.status.ancestors?.filter(a => a.controllerName === 'agentgateway.dev/agentgateway').map(state)
	);
	return [
		states.size > 1 ? 'Partial' : ([...states][0] ?? 'Pending'),
		layers.filter(l => p.spec[l]).join(', '),
		targets(p).map(label).join(', ')
	];
}

export function PolicyDetails({ row, back }: { row: ConfigResource; back: () => void }) {
	const [open, setOpen] = useState(false);
	const p = row.value as Policy;
	const refs = targets(p);
	const uses = (...kinds: string[]) => refs.some(r => r.name && kinds.includes(r.kind));
	const gateways = useConfigResourcesByKind('traffic.gateway', {
		enabled: uses('Gateway'),
		watch: true
	});
	const routes = useConfigResourcesByKind('traffic.route', { enabled: uses('HTTPRoute') });
	const destinations = useConfigResourcesByKind('llm.provider', {
		enabled: uses('Service', 'AgentgatewayBackend', 'EnterpriseAgentgatewayBackend'),
		watch: true
	});
	const link = (r: Ref) => {
		if (!r.name) return label(r);
		const collection =
			r.kind === 'Gateway' ? 'gateways' : r.kind === 'HTTPRoute' ? 'routes' : 'destinations';
		const query = { gateways, routes, destinations }[collection];
		const target =
			!query.error &&
			!query.forbidden &&
			query.data?.resources.find(
				t =>
					t.id === r.name &&
					t.cluster === row.cluster &&
					t.namespace === r.namespace &&
					t.resourceKind === r.kind &&
					(t.apiVersion?.includes('/') ? t.apiVersion.split('/')[0] : '') === r.group
			);
		return target ? (
			<Link
				to="/inventory/$collection"
				params={{ collection }}
				search={{ resource: resourceKey(target) }}
			>
				{label(r)}
			</Link>
		) : (
			`${label(r)} · Unavailable`
		);
	};
	const json = JSON.stringify(
		{
			cluster: row.cluster,
			kind: row.resourceKind,
			apiVersion: row.apiVersion,
			metadata: { name: row.id, namespace: row.namespace, uid: row.uid },
			spec: p.spec,
			status: p.status
		},
		null,
		2
	);
	return (
		<Panel>
			<div className="key-toolbar">
				<Space>
					<h2>{row.id}</h2>
					<TrafficStatus status={policySummary(row)[0]} />
				</Space>
				<Space>
					<Button onClick={() => setOpen(true)}>JSON Viewer</Button>
					<Button onClick={back}>Back to list</Button>
				</Space>
			</div>
			<Descriptions column={2}>
				<Descriptions.Item label="Type">{row.resourceKind}</Descriptions.Item>
				<Descriptions.Item label="Namespace">{row.namespace}</Descriptions.Item>
				<Descriptions.Item label="Cluster">{row.cluster}</Descriptions.Item>
				{p.spec.strategy?.inheritance && (
					<Descriptions.Item label="Inheritance">{p.spec.strategy.inheritance}</Descriptions.Item>
				)}
				{layers.map(
					l =>
						p.spec[l] && (
							<Descriptions.Item key={l} label={`${l} specs`}>
								{Object.keys(p.spec[l]).join(', ')}
							</Descriptions.Item>
						)
				)}
				<Descriptions.Item label="Targets">
					<Space wrap>
						{refs.map(r => (
							<span key={JSON.stringify(r)}>{link(r)}</span>
						))}
					</Space>
				</Descriptions.Item>
			</Descriptions>
			<Table
				rowKey={a => JSON.stringify([a.ancestorRef, a.controllerName])}
				pagination={false}
				dataSource={p.status.ancestors ?? []}
				scroll={{ x: 760 }}
				columns={[
					{
						title: 'Ancestor',
						render: (_, a) =>
							a.ancestorRef.namespace
								? `${a.ancestorRef.namespace} / ${label(a.ancestorRef)}`
								: label(a.ancestorRef)
					},
					{ title: 'Controller', dataIndex: 'controllerName' },
					{ title: 'Status', render: (_, a) => <TrafficStatus status={state(a)} /> },
					...['Accepted', 'Attached', 'ResolvedRefs'].map(key => ({
						title: key,
						render: (_: unknown, a: Ancestor) =>
							a.conditions[`${key}Reason`] ?? a.conditions[key] ?? '—'
					}))
				]}
			/>
			<Drawer title="JSON Viewer" open={open} onClose={() => setOpen(false)} size="large">
				<p>
					Redacted view. Policy values, imports, private metadata and restricted references are
					omitted or masked.
				</p>
				<Typography.Paragraph copyable={{ text: json }}>
					<pre>{json}</pre>
				</Typography.Paragraph>
			</Drawer>
		</Panel>
	);
}
