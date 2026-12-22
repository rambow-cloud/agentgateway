import { Link } from '@tanstack/react-router';
import { Alert, Button, Checkbox, Input, Segmented, Select, Space, Steps, Tag, Upload } from 'antd';
import { Download, Info, RefreshCw, Search, UploadCloud } from 'lucide-react';
import { useEffect, useMemo, useRef, useState } from 'react';

import { canCompose } from '@/api/runtimeApi';
import { CopyButton } from '@/components/CopyButton';
import { Field, Panel, StatusBanner } from '@/components/Primitives';
import {
	backendResources,
	type Deployment,
	type Exposure,
	type importSpec,
	manifests,
	type Operation,
	routeResources
} from '@/composable';
import { downloadText } from '@/download';
import { useConfigResourcesByKind, useRuntimeInfo } from '@/hooks';
import { destinationRoutes, mcpRouteId } from '@/pages/TrafficInventory';
import '@/pages/Composable.css';

type Draft = ReturnType<typeof importSpec>;
const modes = ['URL Fetch', 'File Upload', 'YAML Editor'];
function ImportPanel({
	loaded,
	raw,
	change
}: {
	loaded?: Draft;
	raw: string;
	change: (raw: string, data?: Draft) => void;
}) {
	const [mode, setMode] = useState(raw ? modes[2] : modes[1]);
	const [url, setUrl] = useState('');
	const [error, setError] = useState('');
	const [busy, setBusy] = useState(false);
	const request = useRef<Worker | null>(null);
	useEffect(() => () => request.current?.terminate(), []);
	function read(source: File | string | null) {
		request.current?.terminate();
		setBusy(true);
		setError('');
		change(typeof source === 'string' ? source : '');
		const worker = new Worker(new URL('./openapi.worker.ts', import.meta.url), { type: 'module' });
		request.current = worker;
		const finish = (error: string) => {
			worker.terminate();
			setBusy(false);
			setError(error);
		};
		worker.onerror = () => finish('Could not start the OpenAPI importer.');
		worker.onmessage = ({ data }) => {
			finish(data.error ?? '');
			if (data.draft) change(data.raw, data.draft);
		};
		worker.postMessage({ source, url });
	}

	return (
		<>
			<h3>Import OpenAPI</h3>
			<p>Select how to import your OpenAPI file.</p>
			<Segmented
				options={modes}
				value={mode}
				onChange={v => {
					request.current?.terminate();
					setBusy(false);
					setError('');
					setMode(v);
					change('');
				}}
			/>
			{mode === modes[0] ? (
				<Space.Compact block>
					<Input
						aria-label="OpenAPI URL"
						placeholder="https://example.com/openapi.json"
						value={url}
						onChange={e => {
							setUrl(e.target.value);
							change('');
							request.current?.terminate();
							setBusy(false);
						}}
					/>
					<Button loading={busy} onClick={() => read(null)}>
						Fetch
					</Button>
				</Space.Compact>
			) : mode === modes[1] ? (
				<Upload.Dragger
					accept=".json,.yaml,.yml"
					multiple={false}
					showUploadList={false}
					beforeUpload={file => {
						void read(file);
						return false;
					}}
				>
					<UploadCloud />
					<div>Click to upload OpenAPI File</div>
					<small>or drag & drop (.yaml, .yml, .json — max 5 MiB)</small>
				</Upload.Dragger>
			) : (
				<Input.TextArea
					aria-label="YAML Editor"
					rows={10}
					value={raw}
					onChange={e => read(e.target.value)}
				/>
			)}
			{error && <Alert type="error" message={error} />}
			{loaded && (
				<>
					<div className="compose-valid">
						OpenAPI file is valid · {loaded.operations.length} operations found
					</div>
					{mode !== modes[2] && (
						<details>
							<summary>View loaded file</summary>
							<pre>{raw}</pre>
						</details>
					)}
				</>
			)}
		</>
	);
}

function Operations({
	all,
	selected,
	select
}: {
	all: Operation[];
	selected: Operation[];
	select: (selected: Operation[]) => void;
}) {
	const [active, focus] = useState(all[0]);
	const [query, search] = useState('');
	const selectedOp = selected.find(
		o => o.id === active.id && o.method === active.method && o.path === active.path
	);
	const included = new Set(selected.map(o => o.method + o.path));
	return (
		<>
			<h3>Compose MCP Server</h3>
			<p>Select which API paths and parameters should be made available through your MCP server.</p>
			<div className="compose-selection">
				<div>
					<div className="key-toolbar">
						<strong>PATHS</strong>
						<Button size="small" onClick={() => select(selected.length ? [] : all)}>
							{selected.length ? 'Select none' : 'Select all'}
						</Button>
					</div>
					<Input
						prefix={<Search size={14} />}
						placeholder="Filter paths..."
						value={query}
						onChange={e => search(e.target.value)}
					/>
					<div className="compose-paths">
						{all
							.filter(o =>
								[o.id, o.method, o.path].join(' ').toLowerCase().includes(query.toLowerCase())
							)
							.map(o => (
								<div key={o.method + o.path} className={active === o ? 'active' : ''}>
									<Checkbox
										aria-label={`Include ${o.id}`}
										checked={included.has(o.method + o.path)}
										onChange={e => {
											focus(o);
											select(
												e.target.checked
													? [...selected, o]
													: selected.filter(r => r.method !== o.method || r.path !== o.path)
											);
										}}
									/>
									<button type="button" onClick={() => focus(o)}>
										<Tag>{o.method}</Tag>
										<code>{o.path}</code>
										<strong>{o.id}</strong>
										<small>{o.description}</small>
									</button>
								</div>
							))}
					</div>
				</div>
				<div>
					<strong>PATH PARAMETERS</strong>{' '}
					<code>
						{active.method} {active.path}
					</code>
					{!active.args.length && <p>No parameters for this path.</p>}
					{active.args.map(a => (
						<div key={a.name}>
							<Checkbox
								checked={selectedOp?.args.includes(a) ?? false}
								disabled={a.required || !selectedOp}
								onChange={e =>
									select(
										selected.map(o =>
											o === selectedOp
												? {
														...o,
														args: e.target.checked ? [...o.args, a] : o.args.filter(p => p !== a)
													}
												: o
										)
									)
								}
							>
								{a.name} · {a.location}
								{a.required ? ' · required' : ''}
							</Checkbox>
						</div>
					))}
				</div>
			</div>
		</>
	);
}

function preview(generate: () => unknown[]) {
	try {
		return { yaml: manifests(generate()) };
	} catch (e) {
		return { error: e instanceof Error ? e.message : 'Invalid configuration.' };
	}
}

function Manifest({ value, filename }: { value: ReturnType<typeof preview>; filename: string }) {
	if (!value.yaml) return <Alert type="warning" message={value.error} />;
	return (
		<div>
			<div className="key-toolbar">
				<span>Review and apply with kubectl.</span>
				<Space>
					<Button
						icon={<Download size={15} />}
						onClick={() => downloadText(value.yaml ?? '', `${filename}.yaml`, 'application/yaml')}
					>
						Download
					</Button>
					<CopyButton value={value.yaml} />
				</Space>
			</div>
			<pre>{value.yaml}</pre>
		</div>
	);
}
function Configure({ d, update }: { d: Deployment; update: (d: Deployment) => void }) {
	return (
		<>
			<h3>Deploy MCP Server</h3>
			<p>Deploy the composed MCP server to your cluster.</p>
			<div className="compose-config">
				<Field label="MCP Server Name">
					<Input value={d.name} onChange={e => update({ ...d, name: e.target.value })} />
				</Field>
				<Field label="Upstream Name">
					<Input value={d.upstream} onChange={e => update({ ...d, upstream: e.target.value })} />
				</Field>
				<Field label="MCP & Upstream Namespace">
					<Input value={d.namespace} onChange={e => update({ ...d, namespace: e.target.value })} />
				</Field>
				<Field label="Upstream host">
					<Input value={d.host} onChange={e => update({ ...d, host: e.target.value })} />
				</Field>
				<Field label="Upstream port">
					<Input
						type="number"
						value={d.port || ''}
						onChange={e => update({ ...d, port: e.target.valueAsNumber })}
					/>
				</Field>
				<Checkbox checked={d.tls} onChange={e => update({ ...d, tls: e.target.checked })}>
					TLS
				</Checkbox>
			</div>
		</>
	);
}
// Match encoding/json's stable object order and string escaping.
function canonical(v: unknown): string {
	if (Array.isArray(v)) return `[${v.map(canonical).join(',')}]`;
	if (v && typeof v === 'object') {
		const obj = v as Record<string, unknown>;
		return `{${Object.keys(obj)
			.sort()
			.map(k => `${canonical(k)}:${canonical(obj[k])}`)
			.join(',')}}`;
	}
	return JSON.stringify(v).replace(
		/[<>&\u2028\u2029]/g,
		c => `\\u${c.charCodeAt(0).toString(16).padStart(4, '0')}`
	);
}
function useDeployment(d: Deployment, selected: Operation[], prefix: string) {
	const desired = useMemo(() => {
		try {
			return backendResources(d, selected, prefix);
		} catch {
			return [];
		}
	}, [d, selected, prefix]);
	const [verified, setVerified] = useState<{ desired: typeof desired; digests: string[] }>();
	useEffect(() => {
		let active = true;
		if (crypto.subtle)
			void Promise.all(
				desired.map(async ({ spec }) => {
					const digest = await crypto.subtle.digest(
						'SHA-256',
						new TextEncoder().encode(canonical(spec))
					);
					return Array.from(new Uint8Array(digest), b => b.toString(16).padStart(2, '0')).join('');
				})
			).then(digests => {
				if (active) setVerified({ desired, digests });
			});
		return () => {
			active = false;
		};
	}, [desired]);
	return verified?.desired === desired ? verified.digests : [];
}
function Publish({
	route,
	setRoute,
	draft,
	selected,
	back
}: {
	route: Exposure | undefined;
	setRoute: (r?: Exposure) => void;
	draft: Draft;
	selected: Operation[];
	back: (deployment: Deployment) => void;
}) {
	const [d, update] = useState(draft.deployment);

	const providers = useConfigResourcesByKind('llm.provider', { watch: true, view: 'destinations' });
	const gateways = useConfigResourcesByKind('traffic.gateway', { watch: true, enabled: !!route });
	const routes = useConfigResourcesByKind('traffic.route', { watch: true, enabled: !!route });
	const policies = useConfigResourcesByKind('traffic.policy', { watch: true, enabled: !!route });
	const queries = route ? [providers, gateways, routes, policies] : [providers];
	const unavailable = queries.some(q => q.isError || q.forbidden || q.data?.partial);
	function backend(id: string, type: string) {
		return providers.data?.resources.find(
			row =>
				row.id === id &&
				row.namespace === d.namespace &&
				row.resourceKind === 'EnterpriseAgentgatewayBackend' &&
				(row.value as { type?: string }).type === type
		);
	}
	const upstream = backend(d.upstream, 'static');
	const server = backend(d.name, 'entMcp');
	const [upDigest, mcpDigest] = useDeployment(d, selected, draft.prefix);
	const ready =
		!unavailable &&
		!!upDigest &&
		!!mcpDigest &&
		!!server?.cluster &&
		upstream?.cluster === server.cluster &&
		(upstream.value as { specDigest?: string }).specDigest === upDigest &&
		(server.value as { specDigest?: string }).specDigest === mcpDigest;
	const visible = ready
		? (gateways.data?.resources.filter(
				g => g.cluster === server?.cluster && g.resourceKind === 'Gateway'
			) ?? [])
		: [];
	const gateway = visible.find(
		g => g.id === route?.gateway && g.namespace === route?.gatewayNamespace
	);
	const match = routes.data?.resources.find(
		row =>
			row.namespace === route?.namespace &&
			row.cluster === server?.cluster &&
			row.id === route?.name
	);
	const policy = policies.data?.resources.find(
		row =>
			row.namespace === route?.namespace &&
			row.cluster === server?.cluster &&
			row.resourceKind === 'AgentgatewayPolicy' &&
			row.id === `${route?.name}-cors`
	);
	const attachment = (
		policy?.value as {
			spec?: {
				targetRefs?: { kind: string; name: string; namespace: string }[];
				traffic?: { cors?: string };
			};
		}
	)?.spec;
	const path = route?.path || `/${d.name}-mcp`;
	const observed = match?.value as
		| {
				parents?: { name: string; namespace: string }[];
				rules?: {
					matches: string[];
					destinations: { name: string; kind: string; namespace: string }[];
				}[];
		  }
		| undefined;
	const linked =
		route &&
		ready &&
		gateway &&
		server &&
		match &&
		destinationRoutes(server, [match]).length &&
		observed?.parents?.some(p => p.name === gateway.id && p.namespace === gateway.namespace) &&
		observed.rules?.some(
			r =>
				r.matches?.includes(`PathPrefix: ${path}`) &&
				r.destinations?.some(
					t => t.name === d.name && t.namespace === d.namespace && t.kind === server.resourceKind
				)
		) &&
		attachment?.traffic?.cors &&
		attachment.targetRefs?.some(
			t => t.kind === 'HTTPRoute' && t.name === route.name && t.namespace === route.namespace
		);
	const mcp =
		linked && match && server && path === match.mcpPath ? mcpRouteId(match, server) : undefined;
	const config = route
		? gateway
			? preview(() => routeResources(d, { ...route, path }))
			: { error: 'Select an available gateway for the deployed backends.', yaml: undefined }
		: preview(() => backendResources(d, selected, draft.prefix));
	return (
		<>
			{route ? (
				<>
					<h3>Expose MCP Server</h3>
					<p>Route traffic from an existing Gateway to your MCP server.</p>
					<div className="compose-config">
						<Field label="Name">
							<Input
								value={route.name}
								onChange={e => setRoute({ ...route, name: e.target.value })}
							/>
						</Field>
						<Field label="Namespace">
							<Input
								value={route.namespace}
								onChange={e => setRoute({ ...route, namespace: e.target.value })}
							/>
						</Field>
						<Field label="Path override (optional)">
							<Input
								value={route.path}
								placeholder={path}
								onChange={e => setRoute({ ...route, path: e.target.value })}
							/>
						</Field>
						<Field label="Gateway">
							<Select
								placeholder="Select a gateway"
								value={gateway?.uid}
								options={visible.map(g => ({ value: g.uid, label: `${g.namespace}/${g.id}` }))}
								onChange={uid => {
									const g = visible.find(o => o.uid === uid);
									if (g) setRoute({ ...route, gateway: g.id, gatewayNamespace: g.namespace ?? '' });
								}}
							/>
						</Field>
					</div>
					<Alert
						type="warning"
						message="The generated policy allows all origins, headers and methods. Restrict CORS before production use."
					/>
					{route.namespace !== d.namespace && (
						<Alert
							type="info"
							message="Cross-namespace backend references require a ReferenceGrant in the backend namespace."
						/>
					)}
				</>
			) : (
				<Configure d={d} update={update} />
			)}
			<Manifest value={config} filename={route?.name ?? d.name} />
			<div className="key-toolbar">
				<Button onClick={() => (route ? setRoute(undefined) : back(d))}>Back</Button>
				<Space wrap>
					{!crypto.subtle
						? 'Use HTTPS or localhost to verify deployed backends.'
						: unavailable
							? 'Inventory unavailable or incomplete. Check your permissions.'
							: route
								? linked
									? 'Route and policy detected.'
									: 'Waiting for the route and policy…'
								: ready
									? 'Both backends detected.'
									: 'Waiting for matching backend configurations…'}
					<Button
						aria-label="Refresh inventory"
						icon={<RefreshCw size={14} />}
						loading={queries.some(q => q.isFetching)}
						onClick={() =>
							queries.forEach(q => {
								if (!q.forbidden) void q.refetch();
							})
						}
					/>
					{route ? (
						linked && match && config.yaml ? (
							<>
								<Link
									to="/inventory/$collection"
									params={{ collection: 'routes' }}
									search={{ resource: match.uid }}
								>
									View route
								</Link>
								{mcp && (
									<Link to="/llm/playground" search={{ mcp }}>
										Continue
									</Link>
								)}
							</>
						) : null
					) : (
						<Button
							type="primary"
							disabled={!ready || !config.yaml}
							onClick={() =>
								setRoute({
									name: `${d.name}-route`,
									path: `/${d.name}-mcp`,
									namespace: d.namespace,
									gateway: '',
									gatewayNamespace: ''
								})
							}
						>
							Continue
						</Button>
					)}
				</Space>
			</div>
		</>
	);
}
export function ComposablePage() {
	const runtime = useRuntimeInfo();
	const [route, setRoute] = useState<Exposure>();
	const [step, setStep] = useState(0);
	const [draft, setDraft] = useState<Draft>();
	const [raw, setRaw] = useState('');
	const [selected, select] = useState<Operation[]>([]);
	if (!canCompose(runtime.data?.ui))
		return (
			<StatusBanner state="info" title="Access unavailable">
				Composable MCP requires Kubernetes inventory access.
			</StatusBanner>
		);
	return (
		<Panel className="compose-wizard">
			<div>
				<div className="key-toolbar">
					<h2>Composable MCP</h2>
					<a
						href="https://docs.solo.io/agentgateway/kubernetes/latest/documentation/mcp/composable/#ui"
						target="_blank"
						rel="noopener noreferrer"
						aria-label="Composable MCP documentation"
					>
						<Info size={17} />
					</a>
				</div>
				<p>Compose a new MCP server from an existing OpenAPI service.</p>
			</div>
			<Steps
				current={route ? 3 : step}
				labelPlacement="vertical"
				items={['Import', 'Compose', 'Deploy', 'Expose'].map(title => ({ title }))}
			/>
			{step === 0 && (
				<ImportPanel
					raw={raw}
					loaded={draft}
					change={(value, data) => {
						setRaw(value);
						setDraft(data);
						select(data?.operations ?? []);
					}}
				/>
			)}
			{step === 1 && draft && (
				<Operations all={draft.operations} selected={selected} select={select} />
			)}
			{step < 2 && (
				<div className="key-toolbar">
					<div>{step > 0 && <Button onClick={() => setStep(step - 1)}>Back</Button>}</div>
					<Button
						type="primary"
						disabled={!draft || (step === 1 && !selected.length)}
						onClick={() => setStep(step + 1)}
					>
						Continue
					</Button>
				</div>
			)}
			{step >= 2 && draft && (
				<Publish
					route={route}
					setRoute={setRoute}
					draft={draft}
					selected={selected}
					back={deployment => {
						setDraft({ ...draft, deployment });
						setStep(1);
					}}
				/>
			)}
		</Panel>
	);
}
