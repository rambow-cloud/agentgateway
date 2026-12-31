import { useQuery } from '@tanstack/react-query';
import { Link, useNavigate, useParams, useSearch } from '@tanstack/react-router';
import { Button, Descriptions, Input, Select, Space, Table, Tag } from 'antd';
import { Bot, ChevronRight, Network, RefreshCw, Route, Search, Server } from 'lucide-react';
import { useState } from 'react';

import type { ConfigResource, ConfigResourceKind } from '@/api/configResourcesApi';
import { analyticsSummary } from '@/api/logsApi';
import { GovernancePanel } from '@/components/GovernancePanel';
import { PageHeader, Panel, StatusBanner } from '@/components/Primitives';
import { useConfigDumpMode, useConfigResourcesByKind, useRuntimeInfo } from '@/hooks';
import { canConfigure } from '@/navigation';
import { DestinationDetails } from '@/pages/DestinationDetails';
import { DumpPoliciesPage } from '@/pages/DumpPolicies';
import { PolicyDetails, policySummary } from '@/pages/PolicyInventory';
import { destinationSummary, listenerSummary, TargetDetails } from '@/pages/ResourceTargets';
import { routeKey, useRouteStats } from '@/pages/RouteMetrics';
import { TrafficDetails, TrafficStatus, trafficSummary } from '@/pages/TrafficInventory';
import { resourceKey } from '@/trafficInventory';

export const collections = [
	{
		key: 'gateways',
		label: 'Gateways',
		kind: 'traffic.gateway',
		icon: Network,
		configure: '/traffic/gateways'
	},
	{
		key: 'routes',
		label: 'Routes',
		kind: 'traffic.route',
		icon: Route,
		configure: '/traffic/routes'
	},
	{
		key: 'destinations',
		label: 'Destinations',
		kind: 'llm.provider',
		icon: Server,
		configure: undefined
	},
	{ key: 'models', label: 'Models', kind: 'llm.model', icon: Bot, configure: '/llm/models' }
] as const;
type Collection = (typeof collections)[number];

function InventoryCount({ item }: { item: Collection }) {
	const query = useConfigResourcesByKind(item.kind, {
		watch: true,
		view: item.key === 'destinations' ? 'destinations' : undefined
	});
	const Icon = item.icon;
	if (query.forbidden || query.error)
		return (
			<div className="inventory-count">
				<Icon size={18} />
				<span>{item.label}</span>
				<strong>{query.forbidden ? 'Restricted' : 'Unavailable'}</strong>
			</div>
		);
	return (
		<Link to="/inventory/$collection" params={{ collection: item.key }} className="inventory-count">
			<Icon size={18} />
			<span>{item.label}</span>
			<strong>{query.data?.partial ? 'Partial' : (query.data?.resources?.length ?? '…')}</strong>
			<ChevronRight size={15} />
		</Link>
	);
}

export function Dashboard() {
	const runtime = useRuntimeInfo();
	const features = runtime.data?.ui.features;
	const telemetry = Boolean(runtime.data) && features?.telemetry !== false;
	const analytics = features?.logAccess?.analytics !== false;
	const stats = useQuery({
		queryKey: [
			'dashboard',
			runtime.data?.user?.subject,
			runtime.data?.ui.access,
			runtime.data?.ui.governance,
			telemetry,
			features?.logAccess
		],
		queryFn: ({ signal }) =>
			analyticsSummary(
				{
					timeRange: {
						from: new Date(Date.now() - 86400000).toISOString(),
						to: new Date().toISOString()
					},
					bucketSeconds: 3600
				},
				signal
			),
		enabled: telemetry && analytics,
		retry: false,
		staleTime: 30000,
		gcTime: 0
	});
	const total = stats.data?.buckets.reduce(
		(sum, b) => ({
			requests: sum.requests + b.requests,
			errors: sum.errors + b.errors,
			tokens: sum.tokens + b.totalTokens
		}),
		{ requests: 0, errors: 0, tokens: 0 }
	);
	return (
		<div className="page-stack">
			<PageHeader
				title="Gateway Overview"
				description="Current inventory and traffic across your authorized resources."
			/>
			<div className="inventory-counts">
				{collections.map(item => (
					<InventoryCount key={item.key} item={item} />
				))}
			</div>
			<Panel>
				<div className="key-toolbar">
					<strong>Traffic</strong>
					<div style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
						<Tag>Last 24 hours</Tag>
						{stats.data?.updatedAt && (
							<span className="muted-copy">
								Updated {new Date(stats.data.updatedAt).toLocaleTimeString()}
							</span>
						)}
						{telemetry && (
							<Link to="/llm/logs" style={{ fontSize: 13 }}>
								Tracing
							</Link>
						)}
						{runtime.data?.ui.features?.spend && (
							<Link to="/llm/costs" search={{ tab: 'spend' } as never} style={{ fontSize: 13 }}>
								Spend
							</Link>
						)}
					</div>
				</div>
				{telemetry && analytics && total ? (
					<>
						<div className="traffic-totals">
							{[
								['Requests', total.requests.toLocaleString()],
								...(typeof stats.data?.toolCalls === 'number'
									? [['Tool calls', stats.data.toolCalls.toLocaleString()]]
									: []),
								['Tokens', total.tokens.toLocaleString()],
								['Errors', total.errors.toLocaleString()],
								[
									'Error rate',
									total.requests ? `${((total.errors * 100) / total.requests).toFixed(2)}%` : '—'
								]
							].map(([label, value]) => (
								<div key={label}>
									<span>{label}</span>
									<strong>{value}</strong>
								</div>
							))}
						</div>
						{stats.data?.slowRoutes && stats.data.slowRoutes.length > 0 && (
							<div style={{ marginTop: 14 }}>
								<strong style={{ fontSize: 13 }}>Slow routes (p95)</strong>
								<div style={{ display: 'grid', gap: 6, marginTop: 6 }}>
									{stats.data.slowRoutes.map(item => (
										<div
											key={item.route}
											style={{
												display: 'flex',
												justifyContent: 'space-between',
												fontSize: 13,
												gap: 12
											}}
										>
											<Link to="/llm/logs">{item.route}</Link>
											<span className="muted-copy">
												{item.p95Ms.toFixed(1)} ms · {item.requests.toLocaleString()} req ·{' '}
												{item.errors.toLocaleString()} err
											</span>
										</div>
									))}
								</div>
							</div>
						)}
					</>
				) : (
					<span className="muted-copy">
						{!analytics
							? 'Traffic metrics are restricted.'
							: !telemetry
								? 'Connect a telemetry source to see request volume, token usage and errors.'
								: stats.error
									? 'Traffic data is unavailable. Check logging and access permissions.'
									: 'Loading traffic…'}
					</span>
				)}
			</Panel>
			<Resources kind="traffic.gateway" title="Gateways" preview />
			<Resources kind="traffic.route" title="Routes" preview />
		</div>
	);
}

// Only show inventory metadata. Local configuration may also contain credentials.
function summary(row: ConfigResource) {
	const v = (row.value ?? {}) as Record<string, unknown>;
	const list = (key: string) =>
		Array.isArray(v?.[key]) ? v[key].filter(x => typeof x === 'string').join(', ') : '';
	const text = (key: string) => (typeof v?.[key] === 'string' ? v[key] : '');
	switch (row.kind) {
		case 'traffic.policy':
			return policySummary(row);
		case 'llm.model':
			return [
				text('provider') || 'Model',
				text('name'),
				text('visibility') || 'public',
				row.source === 'managed' ? listenerSummary(row) : list('gateways') || text('gateways')
			];
		default:
			return [row.kind.split('.')[0].toUpperCase(), row.id];
	}
}

type Filters = Partial<Record<'cluster' | 'namespace' | 'resource' | 'q', string>>;
type InventoryState = {
	filters: Filters;
	change: (next: Filters, replace?: boolean) => void;
	managed: boolean;
};

function InventoryFilters({
	state,
	resources
}: {
	state: InventoryState;
	resources: ConfigResource[];
}) {
	const { filters, change } = state;
	return (
		<>
			{(['cluster', 'namespace'] as const).map(key => {
				const values = resources
					.filter(row => key === 'cluster' || !filters.cluster || row.cluster === filters.cluster)
					.map(row => row[key])
					.filter((v): v is string => !!v);
				const options = Array.from(new Set(values))
					.sort()
					.map(value => ({ value, label: value }));
				return (
					<Select
						key={key}
						aria-label={key === 'cluster' ? 'Cluster' : 'Namespace'}
						style={{ minWidth: 160 }}
						allowClear
						showSearch
						placeholder={key === 'cluster' ? 'All clusters' : 'All namespaces'}
						options={options}
						value={filters[key]}
						onChange={value =>
							change(
								key === 'cluster' ? { cluster: value, namespace: undefined } : { namespace: value }
							)
						}
					/>
				);
			})}
		</>
	);
}

function ResourceDetails({ row, state }: { row: ConfigResource; state: InventoryState }) {
	const [first, second] = summary(row);
	const labels = row.kind === 'llm.model' ? ['Provider', 'Match'] : ['Type', 'Status'];
	return (
		<Panel>
			<div className="key-toolbar">
				<h2>{row.id}</h2>
				<Button onClick={() => state.change({ resource: undefined })}>Back to list</Button>
			</div>
			<Descriptions column={{ xs: 1, sm: 2 }}>
				{row.namespace && <Descriptions.Item label="Namespace">{row.namespace}</Descriptions.Item>}
				{row.cluster && <Descriptions.Item label="Cluster">{row.cluster}</Descriptions.Item>}
				{row.resourceKind && <Descriptions.Item label="Kind">{row.resourceKind}</Descriptions.Item>}
				{row.apiVersion && (
					<Descriptions.Item label="API version">{row.apiVersion}</Descriptions.Item>
				)}
				<Descriptions.Item label={labels[0]}>{first || '—'}</Descriptions.Item>
				<Descriptions.Item label={labels[1]}>{second || '—'}</Descriptions.Item>
			</Descriptions>
			<TargetDetails row={row} />
		</Panel>
	);
}

function ResourceAction({ row }: { row: ConfigResource }) {
	const runtime = useRuntimeInfo().data;
	if (!runtime || row.source === 'managed') return null;
	if (row.resourceKind === 'Backend')
		return <small>Named backend · managed in the gateway configuration file</small>;
	if (
		!canConfigure(runtime.ui) ||
		row.editable === false ||
		(runtime.ui.configStoreMode === 'hybrid' && row.source === 'file')
	)
		return (
			<small>
				{row.source === 'file' ? 'Read only · defined in the configuration file' : 'Read only'}
			</small>
		);
	if (
		(row.resourceKind && row.resourceKind !== 'Provider') ||
		(!runtime.config && !row.editable) ||
		row.id.startsWith('@index:')
	)
		return null;
	switch (row.kind) {
		case 'llm.provider':
			return (
				<Link
					className="context-link"
					to="/llm/providers"
					hash={'provider=' + encodeURIComponent(row.id)}
				>
					Edit provider
				</Link>
			);
		case 'llm.model':
			return (
				<Link className="context-link" to="/llm/models" hash={'edit=' + encodeURIComponent(row.id)}>
					Edit model
				</Link>
			);
		case 'traffic.gateway':
			return (
				row.id !== 'new' &&
				!row.id.startsWith('listener:') && (
					<Link
						className="context-link"
						to="/traffic/gateways"
						search={{ gatewayId: 'id:' + row.id }}
					>
						Edit gateway
					</Link>
				)
			);
		case 'traffic.route':
			return (
				runtime.config &&
				!runtime.config.binds && (
					<Link
						className="context-link"
						to="/traffic/routes"
						search={{ httpRoute: 'id:' + row.id }}
					>
						Edit HTTP route
					</Link>
				)
			);
		default:
			return null;
	}
}

function Resources({
	kind,
	title,
	preview = false,
	state
}: {
	kind: ConfigResourceKind;
	title: string;
	preview?: boolean;
	state?: InventoryState;
}) {
	const query = useConfigResourcesByKind(kind, {
		watch: true,
		view: kind === 'llm.provider' ? 'destinations' : undefined
	});
	const traffic = kind === 'traffic.gateway' || kind === 'traffic.route';
	const relatedRoutes = kind === 'traffic.gateway' || kind === 'llm.provider';
	const routes = useConfigResourcesByKind('traffic.route', { enabled: relatedRoutes });
	const related = routes.forbidden || routes.error ? [] : (routes.data?.resources ?? []);
	const [localSearch, setSearch] = useState('');
	const filters = state?.filters;
	const search = filters?.q ?? localSearch;
	const resources = query.data?.resources ?? [];
	const rows = resources
		.filter(
			row =>
				(!filters?.cluster || filters.cluster === row.cluster) &&
				(!filters?.namespace || filters.namespace === row.namespace)
		)
		.map(row => {
			const info = traffic ? trafficSummary(row, related) : undefined;
			return {
				...row,
				details: info
					? Object.values(info)
					: kind === 'llm.provider'
						? destinationSummary(row, related)
						: summary(row),
				info
			};
		})
		.filter(row =>
			[row.id, row.cluster, row.namespace, row.resourceKind, ...row.details]
				.join(' ')
				.toLowerCase()
				.includes(search.toLowerCase().trim())
		);
	const active =
		state?.managed &&
		kind === 'traffic.route' &&
		!filters?.resource &&
		query.isSuccess &&
		!query.forbidden
			? rows.filter(r => r.info?.status === 'Active')
			: [];
	const { metrics, stats, enabled, limitReason } = useRouteStats(
		active[0]?.cluster,
		active.map(routeKey).sort()
	);
	if (preview && query.forbidden) return null;
	if (query.forbidden)
		return (
			<StatusBanner state="warn" title={`${title} are restricted`}>
				Your current permissions do not include this collection.
			</StatusBanner>
		);
	if (query.error)
		return (
			<StatusBanner state="bad" title={`Unable to load ${title}`}>
				{query.error.message}
			</StatusBanner>
		);
	const warning = (query.data?.partial || (relatedRoutes && routes.data?.partial)) && (
		<StatusBanner state="warn" title="Partial results">
			Some namespaces could not be read. Only verified resources are shown.
		</StatusBanner>
	);
	if (state && filters?.resource && !query.isLoading) {
		const selected = rows.find(row => resourceKey(row) === filters.resource);
		if (selected)
			return (
				<>
					{warning}
					<ResourceAction row={selected} />
					{kind === 'traffic.policy' ? (
						<PolicyDetails row={selected} back={() => state.change({ resource: undefined })} />
					) : traffic ? (
						<TrafficDetails
							key={resourceKey(selected)}
							row={selected}
							back={() => state.change({ resource: undefined })}
						/>
					) : kind === 'llm.provider' ? (
						<DestinationDetails
							key={resourceKey(selected)}
							row={selected}
							routes={related}
							unavailable={!routes.isSuccess || routes.forbidden}
							back={() => state.change({ resource: undefined })}
						/>
					) : (
						<ResourceDetails row={selected} state={state} />
					)}
				</>
			);
		return (
			<StatusBanner
				state="warn"
				title={query.data?.partial ? 'Could not verify this resource' : 'Resource unavailable'}
			>
				This resource is outside your current view or no longer available.
				<Button
					onClick={() =>
						state.change(
							{ resource: undefined, cluster: undefined, namespace: undefined, q: undefined },
							true
						)
					}
				>
					Back to list
				</Button>
			</StatusBanner>
		);
	}

	return (
		<Panel className={state && 'inventory-list'}>
			{warning}
			<div className="key-toolbar" style={warning ? { marginTop: 12 } : undefined}>
				{!state && (
					<Space>
						<strong>{title}</strong>
						<Tag>{rows.length}</Tag>
					</Space>
				)}
				{preview ? (
					<Link
						to="/inventory/$collection"
						params={{ collection: kind === 'traffic.gateway' ? 'gateways' : 'routes' }}
					>
						View all
					</Link>
				) : (
					<Space wrap>
						<Input
							prefix={<Search size={16} />}
							placeholder={`Search ${title.toLowerCase()}...`}
							aria-label={`Search ${title.toLowerCase()}`}
							value={search}
							onChange={e =>
								state
									? state.change({ q: e.target.value || undefined }, true)
									: setSearch(e.target.value)
							}
							allowClear
						/>
						{state?.managed && <InventoryFilters state={state} resources={resources} />}
						<Button
							aria-label="Refresh"
							icon={<RefreshCw size={15} />}
							loading={query.isFetching}
							onClick={() => {
								void query.refetch();
								if (enabled) void stats.refetch();
							}}
						/>
					</Space>
				)}
			</div>
			{limitReason && <small>{limitReason} Narrow your search to see p95.</small>}
			<Table<(typeof rows)[number]>
				rowKey={resourceKey}
				scroll={{ x: 640 }}
				pagination={preview ? false : { hideOnSinglePage: true, pageSize: 15 }}
				loading={query.isLoading}
				dataSource={preview ? rows.slice(0, 3) : rows}
				columns={[
					{
						title: 'Name',
						dataIndex: 'id',
						sorter: (a, b) => a.id.localeCompare(b.id),
						render: (name, row) =>
							state ? (
								<Button
									type="link"
									className="inventory-name"
									onClick={() => state.change({ resource: resourceKey(row) })}
								>
									{name}
								</Button>
							) : (
								<strong>{name}</strong>
							)
					},

					...(state?.managed
						? (['namespace', 'cluster'] as const).map(key => ({
								title: key === 'namespace' ? 'Namespace' : 'Cluster',
								dataIndex: key,
								sorter: (a: ConfigResource, b: ConfigResource) =>
									(a[key] || '').localeCompare(b[key] || '')
							}))
						: []),
					...(traffic
						? [
								{
									title: 'Status',
									sorter: (a: (typeof rows)[number], b: (typeof rows)[number]) =>
										(a.info?.status ?? 'Pending').localeCompare(b.info?.status ?? 'Pending'),
									render: (_: unknown, r: (typeof rows)[number]) => (
										<TrafficStatus status={r.info?.status ?? 'Pending'} />
									)
								},
								...(kind === 'traffic.route'
									? [{ title: 'Match', dataIndex: ['info', 'matches'] }]
									: [{ title: 'Routes', dataIndex: ['info', 'associations'] }]),
								{ title: 'Destinations', dataIndex: ['info', 'destinations'] },
								...(kind === 'traffic.route'
									? [
											{ title: 'Gateways', dataIndex: ['info', 'associations'] },
											{
												title: 'p95',
												render: (_: unknown, r: ConfigResource) => {
													const ms = metrics?.data[routeKey(r)]?.p95Ms;
													return ms == null ? (
														'—'
													) : (
														<span title="p95 over the last 5 minutes">{ms.toFixed(1)} ms</span>
													);
												}
											}
										]
									: [])
							]
						: [
								...(kind === 'traffic.policy'
									? [
											{
												title: 'Status',
												render: (_: unknown, row: (typeof rows)[number]) => (
													<TrafficStatus status={row.details[0]} />
												)
											},
											{ title: 'Type', dataIndex: ['details', 1] },
											{ title: 'Targets', dataIndex: ['details', 2] }
										]
									: kind === 'llm.provider'
										? [
												{
													title: 'Status',
													render: (_: unknown, row: (typeof rows)[number]) => (
														<TrafficStatus status={row.details[1]} />
													)
												},
												{ title: 'Type', dataIndex: ['details', 0] },
												{ title: 'Routes', dataIndex: ['details', 2] }
											]
										: [
												{
													title: kind === 'llm.model' ? 'Provider' : 'Type',
													dataIndex: ['details', 0]
												},
												{ title: 'Match', dataIndex: ['details', 1] }
											]),
								...(kind === 'llm.model'
									? [
											{ title: 'Visibility', dataIndex: ['details', 2] },
											{
												title: state?.managed ? 'Listeners / rules' : 'Gateways',
												dataIndex: ['details', 3]
											}
										]
									: []),
								{
									title: 'Source',
									dataIndex: state?.managed || kind === 'llm.provider' ? 'resourceKind' : 'source'
								}
							])
				]}
			/>
		</Panel>
	);
}

export function InventoryPage() {
	const { collection } = useParams({ from: '/app/inventory/$collection' });
	const runtime = useRuntimeInfo();
	const filters = useSearch({ from: '/app/inventory/$collection' });
	const navigate = useNavigate({ from: '/inventory/$collection' });
	const state: InventoryState = {
		filters,
		managed: runtime.data?.ui.gatewayMode === 'managed',
		change: (next, replace = false) => {
			void navigate({ replace, search: { ...filters, ...next }, resetScroll: false });
		}
	};
	const item = collections.find(i => i.key === collection);
	if (!item) return <StatusBanner state="warn" title="Unknown collection" />;
	return (
		<div className="page-stack">
			<Resources key={item.kind} kind={item.kind} title={item.label} state={state} />
		</div>
	);
}

export function InventoryPolicies() {
	const mode = useConfigDumpMode();
	const filters = useSearch({ from: '/app/traffic/policies' });
	const navigate = useNavigate({ from: '/traffic/policies' });
	const runtime = useRuntimeInfo();
	if (mode.data?.mode === 'dump') return <DumpPoliciesPage />;
	if (runtime.data?.ui.governance?.permissions['traffic.policy']?.includes('list')) {
		return (
			<div className="page-stack">
				<PageHeader title="Policies" />
				<Resources
					kind="traffic.policy"
					title="Policies"
					state={{
						filters,
						managed: true,
						change: (next, replace = false) =>
							void navigate({ replace, search: { ...filters, ...next }, resetScroll: false })
					}}
				/>
			</div>
		);
	}
	const config = runtime.data?.config;
	return (
		<div className="page-stack">
			<PageHeader title="Policies" description="Inspect policies and the resources they protect." />
			<GovernancePanel kind="policies" />
			{!runtime.data?.ui.governance && !config?.llm && !config?.mcp && (
				<StatusBanner state="info" title="No policies configured">
					Enable a gateway service to configure policies.
				</StatusBanner>
			)}
			{runtime.data?.ui.features?.configuration !== false && runtime.data?.config?.llm && (
				<Resources kind="llm.policy" title="LLM policies" />
			)}
			{runtime.data?.config?.mcp && <Resources kind="mcp.policy" title="MCP policies" />}
		</div>
	);
}
