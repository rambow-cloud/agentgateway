import { Button, Checkbox, Input, InputNumber, Modal, Select, Space, Tag } from 'antd';
import {
	ArrowLeft,
	Cable,
	CheckCircle2,
	ChevronDown,
	Download,
	KeyRound,
	Play,
	RotateCcw,
	Server,
	Settings,
	TextCursorInput,
	UserRound,
	Wrench
} from 'lucide-react';
import { type KeyboardEvent, useEffect, useRef, useState } from 'react';

import { apiBase } from '@/api/base';
import { CopyButton } from '@/components/CopyButton';
import { SecretInput } from '@/components/SecretInput';
import { downloadText } from '@/download';
import '@/pages/ManagedMcp.css';

import {
	connectorMcpVersion,
	type McpAuth,
	McpSessionEnded,
	type McpVersion,
	sendMcpJsonRpc
} from '@/api/playgroundApi';
import { EnumSelector } from '@/components/EnumSelector';
import { MiniMonacoEditor } from '@/components/MiniMonacoEditor';
import {
	ButtonLink,
	Dropdown,
	EmptyState,
	Field,
	FieldGroup,
	JsonBlock,
	PageHeader,
	Panel,
	StatusBanner
} from '@/components/Primitives';
import { connectorAudiences } from '@/connectorHints';
import { contentKeys } from '@/contentKeys';
import { corsNeedsUpdate, currentOrigin, playgroundCorsPolicy } from '@/cors';
import { apiKeyRef, hasKeyValue, keyLabel } from '@/credentialDisplay';
import { isSameOriginUrl, mcpGatewayUrl } from '@/gatewayUrls';
import {
	useConfigResourcesByKind,
	useMcpClientAuth,
	useMcpEndpoints,
	useRuntimeInfo,
	useStoredStringState,
	useUpsertPolicyResource
} from '@/hooks';
import {
	extractMcpTools,
	type McpTool,
	mcpEndpointLabel,
	nextRpcId,
	sendInitializedNotification,
	startMcpSession
} from '@/mcp';
import { ConnectorHints } from '@/pages/Connectors';

type JsonSchema = {
	type?: string | string[];
	properties?: Record<string, JsonSchema>;
	required?: string[];
	description?: string;
	enum?: unknown[];
	items?: JsonSchema;
	default?: unknown;
};

type McpResponse = {
	status: number;
	sessionId: string | null;
	body: unknown;
};
const storageKeys = {
	tool: 'mcpPlaygroundTool',
	endpoint: 'mcpPlaygroundEndpointPath'
};

export function McpPlaygroundPage() {
	const { endpoints, targetsHidden, targetsLoaded, targetsError, corsFor } = useMcpEndpoints();
	const runtime = useRuntimeInfo();
	const hybrid = runtime.data?.ui.configStoreMode === 'hybrid';
	const upsertPolicy = useUpsertPolicyResource();
	const [endpointPath, setEndpointPath] = useStoredStringState(storageKeys.endpoint, '');
	const selectedEndpoint =
		endpoints.find(endpoint => (endpoint.endpoint ?? '') === endpointPath) ?? endpoints[0];
	const targets = selectedEndpoint?.targets ?? [];
	const noServers = !targetsHidden && targetsLoaded && targets.length === 0;
	const targetsPending = !targetsLoaded && !targetsError && !targetsHidden;
	const derivedBaseUrl = mcpGatewayUrl(runtime.data, selectedEndpoint?.path);
	const cors = corsFor(selectedEndpoint);
	const [baseUrlOverride, setBaseUrlOverride] = useState('');
	const [baseUrlTouched, setBaseUrlTouched] = useState(false);
	const baseUrl = (baseUrlTouched ? baseUrlOverride : derivedBaseUrl).trim();
	const [discovery, setDiscovery] = useState<McpResponse | null>(null);
	const [configOpen, setConfigOpen] = useState(true);
	const [sessionId, setSessionId] = useState('');
	const tools = discovery ? extractMcpTools(discovery.body) : [];
	const [toolName, setToolName] = useStoredStringState(storageKeys.tool, '');
	const [argumentValues, setArgumentValues] = useState<Record<string, unknown>>({});
	const [argumentsJson, setArgumentsJson] = useState('{}');
	const [bearerToken, setBearerToken] = useState('');
	const [choice, setChoice] = useState<string | null>(null);
	const { acceptsSession, acceptsKeys } = useMcpClientAuth(selectedEndpoint);
	const configuredUrl = baseUrl === derivedBaseUrl;
	const canUseSession = Boolean(
		configuredUrl && runtime.data?.user && isSameOriginUrl(baseUrl) && acceptsSession
	);
	const email = runtime.data?.user?.email?.trim();
	const showKeys = configuredUrl && acceptsKeys;
	const globalKeys = useConfigResourcesByKind('identity.apiKey', { enabled: showKeys });
	const keys = showKeys
		? (globalKeys.data?.resources ?? []).flatMap(row =>
				hasKeyValue(row.value)
					? [{ value: apiKeyRef(row), label: keyLabel(row.value), token: row.value.key }]
					: []
			)
		: [];
	const selectedKey = keys.find(key => key.value === choice);
	const usingSession = canUseSession && (choice === null || choice === 'session');
	const selection = usingSession
		? 'session'
		: (selectedKey?.value ?? (choice === 'raw' ? 'raw' : 'none'));
	const token = selectedKey?.token ?? (selection === 'raw' ? bearerToken : '');
	const auth: McpAuth = usingSession ? 'session' : token ? { bearerToken: token } : 'none';

	const [result, setResult] = useState<McpResponse | null>(null);
	const [error, setError] = useState<string | null>(null);
	const [loading, setLoading] = useState<'initialize' | 'call' | null>(null);

	const selectedTool = tools.find(tool => tool.name === toolName);
	const needsCors = cors && !isSameOriginUrl(baseUrl) ? corsNeedsUpdate(cors.policy, 'mcp') : false;

	useEffect(() => {
		localStorage.removeItem('mcpPlaygroundArgs');
	}, []);

	const [argumentTool, setArgumentTool] = useState(selectedTool);
	if (argumentTool !== selectedTool) {
		setArgumentTool(selectedTool);
		setArgumentsJson('{}');
		setArgumentValues(
			selectedTool?.inputSchema ? defaultArgumentsFromSchema(selectedTool.inputSchema) : {}
		);
	}

	const activeRequest = useRef<AbortController | null>(null);
	// biome-ignore lint/correctness/useExhaustiveDependencies: abort in-flight requests whenever the connection target changes or unmounts
	useEffect(() => {
		return () => {
			activeRequest.current?.abort();
			activeRequest.current = null;
		};
	}, [baseUrl, selection, token]);

	function beginRequest() {
		activeRequest.current?.abort();
		const controller = new AbortController();
		activeRequest.current = controller;
		return controller;
	}

	function resetSession() {
		activeRequest.current?.abort();
		activeRequest.current = null;
		setLoading(null);
		setDiscovery(null);
		setConfigOpen(true);
		setSessionId('');
		setResult(null);
		setError(null);
	}
	const [connection, setConnection] = useState({ baseUrl, selection, token });
	if (
		connection.baseUrl !== baseUrl ||
		connection.selection !== selection ||
		connection.token !== token
	) {
		setConnection({ baseUrl, selection, token });
		setLoading(null);
		setDiscovery(null);
		setConfigOpen(true);
		setSessionId('');
		setResult(null);
		setError(null);
	}

	async function initialize() {
		const controller = beginRequest();
		const { signal } = controller;
		setLoading('initialize');
		setError(null);
		try {
			const response = await sendMcpJsonRpc({
				baseUrl,
				auth,
				signal,
				body: {
					jsonrpc: '2.0',
					id: nextRpcId(),
					method: 'initialize',
					params: {
						protocolVersion: '2025-03-26',
						capabilities: {},
						clientInfo: {
							name: 'agentgateway-ui',
							version: '0.1.0'
						}
					}
				}
			});
			if (signal.aborted) return;
			checkDiscoveryResponse(response);
			const nextSessionId = response.sessionId ?? sessionId;
			if (response.sessionId) setSessionId(response.sessionId);
			await sendInitializedNotification(baseUrl, nextSessionId, auth, signal);
			if (signal.aborted) return;
			const toolsResponse = await sendMcpJsonRpc({
				baseUrl,
				sessionId: nextSessionId,
				auth,
				signal,
				body: {
					jsonrpc: '2.0',
					id: nextRpcId(),
					method: 'tools/list',
					params: {}
				}
			});
			if (signal.aborted) return;
			checkDiscoveryResponse(toolsResponse);
			setDiscovery(toolsResponse);
			if (toolsResponse.sessionId) setSessionId(toolsResponse.sessionId);
			const nextTools = extractMcpTools(toolsResponse.body);
			setConfigOpen(!nextTools.length);
			if (nextTools.length > 0 && !nextTools.some(tool => tool.name === toolName)) {
				setToolName(nextTools[0].name);
			}
		} catch (err) {
			if (signal.aborted) return;
			setError(err instanceof Error ? err.message : 'MCP initialize failed');
		} finally {
			if (activeRequest.current === controller) {
				activeRequest.current = null;
				setLoading(null);
			}
		}
	}

	async function callTool() {
		if (!selectedTool || loading) return;
		const controller = beginRequest();
		const { signal } = controller;
		setResult(null);
		setLoading('call');
		setError(null);
		try {
			const toolArguments =
				selectedTool?.inputSchema && schemaHasSimpleProperties(selectedTool.inputSchema)
					? argumentsFromForm(selectedTool.inputSchema, argumentValues)
					: parseArguments(argumentsJson);
			const response = await sendMcpJsonRpc({
				baseUrl,
				sessionId,
				auth,
				signal,
				body: {
					jsonrpc: '2.0',
					id: nextRpcId(),
					method: 'tools/call',
					params: {
						name: toolName.trim(),
						arguments: toolArguments
					}
				}
			});
			if (signal.aborted) return;
			setResult(response);
			if (response.sessionId) setSessionId(response.sessionId);
		} catch (err) {
			if (signal.aborted) return;
			setError(err instanceof Error ? err.message : 'MCP tools/call failed');
		} finally {
			if (activeRequest.current === controller) {
				activeRequest.current = null;
				setLoading(null);
			}
		}
	}

	return (
		<div className="page-stack">
			<PageHeader
				title="MCP Playground"
				description="List and call tools through the MCP gateway."
			/>
			{targetsPending ? (
				<StatusBanner state="loading" title="Loading MCP servers" />
			) : (
				<>
					{noServers ? (
						<Panel>
							<EmptyState
								title="No MCP servers yet"
								description="Add an MCP server or enter an endpoint URL under Advanced."
								action={
									<ButtonLink
										color="primary"
										variant="solid"
										to="/mcp/servers"
										icon={<Server size={16} />}
									>
										Add MCP server
									</ButtonLink>
								}
							/>
						</Panel>
					) : null}
					{needsCors ? (
						<StatusBanner
							state="warn"
							title="Browser access is not allowed"
							action={
								hybrid && cors?.fileOwned ? (
									<ButtonLink to="/mcp/policies" hash="cors">
										Configure CORS
									</ButtonLink>
								) : (
									<Button
										disabled={upsertPolicy.isPending}
										onClick={() => {
											if (!cors) return;
											upsertPolicy.mutate({
												kind: 'mcp.policy',
												id: cors.id,
												value: playgroundCorsPolicy(cors.policy, 'mcp')
											});
										}}
									>
										Apply CORS
									</Button>
								)
							}
						>
							Add {currentOrigin()} to the MCP CORS policy and expose Mcp-Session-Id so this
							playground can keep a browser session.
							{upsertPolicy.error ? (
								<div className="field-error" role="alert">
									{upsertPolicy.error.message}
								</div>
							) : null}
						</StatusBanner>
					) : null}
					{targetsError ? (
						<StatusBanner state="bad" title="Configuration API unavailable">
							{targetsError.message}
						</StatusBanner>
					) : null}
					{targetsHidden ? (
						<StatusBanner state="info" title="MCP servers are hidden">
							Your access does not include viewing MCP servers.
						</StatusBanner>
					) : null}
					{error && !discovery ? (
						<StatusBanner state="bad" title="MCP request failed">
							{error}
						</StatusBanner>
					) : null}
					<Panel className="mcp-connection">
						<div className="section-heading mcp-connection-heading">
							<h3>Configuration</h3>
							{discovery && (
								<>
									<span className="mcp-connected" role="status">
										<CheckCircle2 size={15} />
										{tools.length === 1 ? '1 tool available' : `${tools.length} tools available`}
									</span>
									<Button
										type="text"
										size="small"
										disabled={!!loading}
										icon={<RotateCcw size={14} />}
										onClick={() => {
											resetSession();
											setToolName('');
										}}
									>
										Reset
									</Button>
									<Button
										type="text"
										size="small"
										aria-label="Configuration"
										aria-expanded={configOpen}
										icon={<ChevronDown size={16} />}
										onClick={() => setConfigOpen(!configOpen)}
									/>
								</>
							)}
						</div>
						<div hidden={!configOpen}>
							<div className="mcp-connection-fields">
								{endpoints.length > 1 ? (
									<FieldGroup label="Endpoint">
										<Dropdown
											ariaLabel="Endpoint"
											value={selectedEndpoint?.endpoint ?? ''}
											disabled={loading !== null}
											options={endpoints.map(endpoint => ({
												value: endpoint.endpoint ?? '',
												label: mcpEndpointLabel(endpoint)
											}))}
											onChange={value => {
												setEndpointPath(value);
												setBaseUrlTouched(false);
												setBaseUrlOverride('');
												setChoice(null);
												setBearerToken('');
												resetSession();
											}}
										/>
									</FieldGroup>
								) : null}

								<FieldGroup label="Authentication">
									<Dropdown
										ariaLabel="Authentication"
										value={selection}
										disabled={loading !== null}
										options={[
											...(canUseSession
												? [
														{
															value: 'session',
															label: email ? `Signed-in session (${email})` : 'Signed-in session',
															icon: <UserRound size={16} />
														}
													]
												: []),
											...keys.map(({ value, label }) => ({
												value,
												label,
												icon: <KeyRound size={16} />
											})),
											{ value: 'raw', label: 'Bearer token', icon: <TextCursorInput size={16} /> },
											{ value: 'none', label: 'No authentication' }
										]}
										onChange={value => {
											setChoice(value);
											setBearerToken('');
										}}
									/>
								</FieldGroup>
								{selection === 'raw' && (
									<Field label="Bearer token">
										<Input
											value={bearerToken}
											className="masked-secret-input"
											autoComplete="off"
											autoCorrect="off"
											autoCapitalize="none"
											data-1p-ignore="true"
											data-lpignore="true"
											data-form-type="other"
											name="agw-mcp-playground-bearer-token"
											spellCheck={false}
											disabled={loading !== null}
											onChange={event => {
												setBearerToken(event.target.value);
											}}
											placeholder="Enter a token"
										/>
									</Field>
								)}

								{!discovery && (
									<Button
										type="primary"
										icon={<Cable size={16} />}
										loading={loading === 'initialize'}
										disabled={!!loading || !baseUrl || (selection === 'raw' && !token.trim())}
										onClick={initialize}
									>
										Initialize
									</Button>
								)}
							</div>
							<details className="mcp-advanced">
								<summary>
									<span>Advanced</span>
									<ChevronDown size={16} />
								</summary>
								<Field label="MCP endpoint URL">
									<Input
										value={baseUrlTouched ? baseUrlOverride : derivedBaseUrl}
										disabled={loading !== null}
										onChange={event => {
											setBaseUrlTouched(true);
											setBaseUrlOverride(event.target.value);
											setChoice(null);
											setBearerToken('');
										}}
										placeholder={derivedBaseUrl}
									/>
								</Field>
							</details>

							{discovery && (
								<details className="schema-details">
									<summary>Tool list JSON</summary>
									<JsonBlock value={discovery} />
								</details>
							)}
						</div>
					</Panel>
					{discovery && !tools.length && (
						<StatusBanner state="info" title="No tools returned">
							Check the endpoint and bearer token, then reset the connection to try again.
						</StatusBanner>
					)}
					{selectedTool && (
						<section className="playground-shell">
							<Panel className="mcp-tool-form">
								<FieldGroup label="Tool">
									<Dropdown
										ariaLabel="Tool"
										value={toolName}
										disabled={!!loading}
										searchable
										options={tools.map(tool => ({
											value: tool.name,
											label: tool.name,
											searchText: `${tool.name} ${tool.description ?? ''}`
										}))}
										onChange={name => {
											setToolName(name);
											setResult(null);
											setError(null);
										}}
									/>
									{selectedTool.description && (
										<p className="tool-description">{selectedTool.description}</p>
									)}
								</FieldGroup>
								{selectedTool.inputSchema ? (
									<details className="schema-details">
										<summary>Input schema</summary>
										<JsonBlock value={selectedTool.inputSchema} />
									</details>
								) : null}
								{selectedTool.inputSchema && schemaHasSimpleProperties(selectedTool.inputSchema) ? (
									<ToolArgumentsForm
										schema={selectedTool.inputSchema}
										values={argumentValues}
										onChange={setArgumentValues}
										onSubmit={callTool}
									/>
								) : (
									<FieldGroup label="Arguments JSON">
										<MiniMonacoEditor
											language="json"
											value={argumentsJson}
											onChange={setArgumentsJson}
											onSubmit={() => void callTool()}
										/>
									</FieldGroup>
								)}
								<Button
									type="primary"
									icon={<Play size={16} />}
									loading={loading === 'call'}
									disabled={!!loading}
									onClick={callTool}
								>
									Call tool
								</Button>
							</Panel>
							<Panel className="playground-response-panel">
								<div className="section-heading">
									<h3>Result</h3>
								</div>
								{error ? (
									<StatusBanner state="bad" title="Tool call failed">
										{error}
									</StatusBanner>
								) : result ? (
									<McpResultView response={result} />
								) : (
									<p className="mcp-result-placeholder" role="status">
										{loading === 'call' ? 'Calling tool…' : 'Call a tool to see its output here.'}
									</p>
								)}
							</Panel>
						</section>
					)}
				</>
			)}
		</div>
	);
}

function checkDiscoveryResponse(response: McpResponse) {
	const payload = responsePayload(response.body);
	if (payload && typeof payload === 'object' && 'error' in payload && payload.error) {
		const error = payload.error;
		throw new Error(
			typeof error === 'object' && 'message' in error
				? String(error.message)
				: JSON.stringify(error)
		);
	}
}

function parseArguments(value: string) {
	const trimmed = value.trim();
	if (!trimmed) return {};
	const parsed = JSON.parse(trimmed) as unknown;
	if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
		throw new Error('Arguments must be a JSON object.');
	}
	return parsed;
}

function ToolArgumentsForm(props: {
	schema: unknown;
	values: Record<string, unknown>;
	onChange: (values: Record<string, unknown>) => void;
	onSubmit: () => void;
}) {
	const schema = props.schema as JsonSchema;
	const properties = schema.properties ?? {};
	const required = new Set(schema.required ?? []);
	const entries = Object.entries(properties);
	if (entries.length === 0) {
		return <div className="empty-inline">This tool does not declare arguments.</div>;
	}
	return (
		<div className="tool-arguments-form">
			{entries.map(([name, property]) => {
				const type = schemaType(property);
				const label = required.has(name) ? `${name} *` : name;
				const value = props.values[name];
				if (property.enum?.length) {
					return (
						<FieldGroup label={label} key={name}>
							<EnumSelector
								ariaLabel={name}
								value={JSON.stringify(value === undefined ? property.enum[0] : value)}
								options={property.enum.map(option => ({
									value: JSON.stringify(option),
									label: String(option)
								}))}
								onChange={next => props.onChange({ ...props.values, [name]: JSON.parse(next) })}
							/>
							{property.description ? <small>{property.description}</small> : null}
						</FieldGroup>
					);
				}
				if (type === 'boolean') {
					return (
						<Checkbox
							className="option-checkbox"
							key={name}
							checked={Boolean(value)}
							onChange={event =>
								props.onChange({
									...props.values,
									[name]: event.target.checked
								})
							}
							onKeyDown={event => submitOnModEnter(event, props.onSubmit)}
						>
							<span>
								<strong>{label}</strong>
								{property.description ? <small>{property.description}</small> : null}
							</span>
						</Checkbox>
					);
				}
				if (type === 'number' || type === 'integer') {
					return (
						<Field label={label} hint={property.description} key={name}>
							<InputNumber
								style={{ width: '100%' }}
								value={typeof value === 'number' ? value : null}
								onChange={next =>
									props.onChange({ ...props.values, [name]: typeof next === 'number' ? next : '' })
								}
								onKeyDown={event => submitOnModEnter(event, props.onSubmit)}
							/>
						</Field>
					);
				}
				if (type === 'array' || type === 'object') {
					return (
						<FieldGroup label={label} hint={property.description} key={name}>
							<MiniMonacoEditor
								language="json"
								value={typeof value === 'string' ? value : JSON.stringify(value, null, 2)}
								onChange={next =>
									props.onChange({
										...props.values,
										[name]: next
									})
								}
								onSubmit={props.onSubmit}
								placeholder={type === 'array' ? '[]' : '{}'}
							/>
						</FieldGroup>
					);
				}
				return (
					<Field label={label} hint={property.description} key={name}>
						<Input
							value={typeof value === 'string' ? value : ''}
							onChange={event => props.onChange({ ...props.values, [name]: event.target.value })}
							onKeyDown={event => submitOnModEnter(event, props.onSubmit)}
						/>
					</Field>
				);
			})}
		</div>
	);
}

function submitOnModEnter(event: KeyboardEvent, onSubmit: () => void) {
	if ((event.ctrlKey || event.metaKey) && event.key === 'Enter') {
		event.preventDefault();
		onSubmit();
	}
}

function schemaHasSimpleProperties(schema: unknown): schema is JsonSchema {
	return Boolean(
		schema &&
			typeof schema === 'object' &&
			!Array.isArray(schema) &&
			(schema as JsonSchema).properties &&
			typeof (schema as JsonSchema).properties === 'object'
	);
}

function schemaType(schema: JsonSchema) {
	if (Array.isArray(schema.type)) return schema.type.find(type => type !== 'null') ?? 'string';
	return schema.type ?? 'string';
}

function defaultArgumentsFromSchema(schema: unknown) {
	if (!schemaHasSimpleProperties(schema)) return {};
	const values: Record<string, unknown> = {};
	for (const [name, property] of Object.entries(schema.properties ?? {})) {
		if (property.default !== undefined) {
			values[name] = property.default;
			continue;
		}
		if (property.enum?.length) {
			values[name] = property.enum[0];
			continue;
		}
		const type = schemaType(property);
		if (type === 'boolean') values[name] = false;
		else if (type === 'array') values[name] = [];
		else if (type === 'object') values[name] = {};
		else values[name] = '';
	}
	return values;
}

function argumentsFromForm(schema: unknown, values: Record<string, unknown>) {
	if (!schemaHasSimpleProperties(schema)) return values;
	const next: Record<string, unknown> = {};
	for (const [name, property] of Object.entries(schema.properties ?? {})) {
		const value = values[name];
		const type = schemaType(property);
		if (value === undefined || (value === '' && !property.enum?.includes(''))) continue;
		if (type === 'object' || type === 'array') {
			const parsed = typeof value === 'string' ? parseJsonDraft(value) : value;
			if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed) !== (type === 'array'))
				throw Error(`Enter a JSON ${type} for ${name}.`);
			next[name] = parsed;
		} else if (
			(type !== 'integer' && type !== 'number') ||
			(typeof value === 'number' && Number.isFinite(value))
		)
			next[name] = value;
	}
	return next;
}

function parseJsonDraft(value: string) {
	const trimmed = value.trim();
	if (!trimmed) return '';
	try {
		return JSON.parse(trimmed) as unknown;
	} catch {
		return value;
	}
}

function McpResultView(props: { response: McpResponse }) {
	const payload = responsePayload(props.response.body);
	const result =
		payload && typeof payload === 'object' ? (payload as { result?: unknown }).result : undefined;
	const error =
		payload && typeof payload === 'object' ? (payload as { error?: unknown }).error : undefined;
	const toolError =
		!!result && typeof result === 'object' && (result as { isError?: unknown }).isError === true;
	const content =
		result && typeof result === 'object' && Array.isArray((result as { content?: unknown }).content)
			? (result as { content: unknown[] }).content
			: [];
	const contentBlockKeys = contentKeys(content.map(contentBlockKey));
	const structuredContent =
		result && typeof result === 'object'
			? (result as { structuredContent?: unknown }).structuredContent
			: undefined;

	return (
		<div className="mcp-result-view">
			<div className="mcp-result-status">
				<Tag color={error || toolError ? 'error' : 'success'}>
					{error ? 'error' : toolError ? 'tool error' : `HTTP ${props.response.status}`}
				</Tag>
				{props.response.sessionId ? <span className="mono">{props.response.sessionId}</span> : null}
			</div>

			{error ? (
				<div className="mcp-result-card">
					<strong>Error</strong>
					<JsonBlock value={error} />
				</div>
			) : content.length > 0 || structuredContent !== undefined ? (
				<div className="mcp-result-card">
					{toolError && <strong>Tool error</strong>}
					{content.map((item, index) => (
						<ContentBlock block={item} key={contentBlockKeys[index]} />
					))}
					{structuredContent !== undefined ? (
						<details className="schema-details" open>
							<summary>Structured content</summary>
							<JsonBlock value={structuredContent} />
						</details>
					) : null}
				</div>
			) : (
				<div className="mcp-result-card">
					{toolError && <strong>Tool error</strong>}
					<JsonBlock value={result ?? props.response.body} />
				</div>
			)}

			<details className="schema-details">
				<summary>Raw JSON</summary>
				<JsonBlock value={props.response} />
			</details>
		</div>
	);
}

// Keyed by type and URI, never the whole block: an image block carries its base64 data.
function contentBlockKey(item: unknown) {
	if (!item || typeof item !== 'object') return typeof item;
	const block = item as { type?: unknown; uri?: unknown; resource?: { uri?: unknown } | null };
	const uri = block.uri ?? block.resource?.uri;
	return typeof uri === 'string' ? `${String(block.type)}:${uri}` : String(block.type);
}

function ContentBlock(props: { block: unknown }) {
	if (!props.block || typeof props.block !== 'object') return <JsonBlock value={props.block} />;
	const block = props.block as {
		type?: unknown;
		text?: unknown;
		data?: unknown;
		mimeType?: unknown;
	};
	if (block.type === 'text' && typeof block.text === 'string') {
		return <div className="mcp-text-output">{block.text}</div>;
	}
	if (block.type === 'image' && typeof block.data === 'string') {
		const mimeType = typeof block.mimeType === 'string' ? block.mimeType : 'image/png';
		if (/^image\/(png|jpeg|gif|webp)$/i.test(mimeType)) {
			return (
				<img
					className="mcp-image-output"
					src={`data:${mimeType};base64,${block.data}`}
					alt="MCP tool output"
				/>
			);
		}
		return <JsonBlock value={props.block} />;
	}
	if (block.type === 'resource') {
		return (
			<details className="schema-details" open>
				<summary>Resource</summary>
				<JsonBlock value={props.block} />
			</details>
		);
	}
	return <JsonBlock value={props.block} />;
}

function responsePayload(body: unknown) {
	return Array.isArray(body) ? body[0] : body;
}

// Tool descriptions and form fields are supplied by an external server.
function validToolForm(tool: McpTool) {
	const schema = tool.inputSchema as JsonSchema | undefined;
	return (
		(!tool.description || typeof tool.description === 'string') &&
		schema?.type === 'object' &&
		(!schema.required ||
			(Array.isArray(schema.required) && schema.required.every(k => typeof k === 'string'))) &&
		Object.values(schema.properties ?? {}).every(
			p =>
				p &&
				typeof p === 'object' &&
				(!p.description || typeof p.description === 'string') &&
				(!p.enum || Array.isArray(p.enum))
		)
	);
}

export function ManagedMcpPlayground({
	route,
	switchRoute
}: {
	route: { name: string; backend?: string; gateway?: string; port?: number; query: string };
	switchRoute: () => void;
}) {
	const [token, setToken] = useState('');
	const backend = useRuntimeInfo().data?.ui.features?.connectors && route.backend;
	const [session, setSession] = useState<{
		id: string;
		version: McpVersion;
		tools: McpTool[];
		hints: Set<string>;
	}>();
	const [tool, select] = useState<McpTool>();
	const [values, setValues] = useState<Record<string, unknown>>({});
	const [schema, showSchema] = useState(false);
	const [result, setResult] = useState<{
		isError?: boolean;
		content?: unknown;
		structuredContent?: unknown;
	}>();
	const [error, setError] = useState('');
	const [busy, setBusy] = useState(false);
	const pending = useRef<AbortController | null>(null);
	useEffect(() => () => pending.current?.abort(), []);
	function choose(next?: McpTool) {
		select(next);
		setValues(defaultArgumentsFromSchema(next?.inputSchema));
		setResult(undefined);
		setError('');
	}
	async function submit() {
		if (pending.current) return;
		const controller = new AbortController();
		pending.current = controller;
		const auth = { bearerToken: token, routeQuery: route.query };
		const request = { baseUrl: apiBase, auth, signal: controller.signal };
		setBusy(true);
		setError('');
		setResult(undefined);
		try {
			if (!session) {
				const { id, version, instructions } = await startMcpSession(
					apiBase,
					'agentgateway-playground',
					auth,
					controller.signal,
					backend ? connectorMcpVersion : undefined
				);
				const response = await sendMcpJsonRpc({
					...request,
					version,
					sessionId: id,
					body: { jsonrpc: '2.0', id: nextRpcId(), method: 'tools/list', params: {} }
				});
				const tools = extractMcpTools(response.body);
				if (tools.some(t => !validToolForm(t))) throw Error('Invalid MCP tool definition.');
				setSession({
					id,
					version,
					tools,
					hints: backend ? connectorAudiences(instructions, backend) : new Set()
				});
			} else if (tool) {
				const args = argumentsFromForm(tool.inputSchema, values);
				const required = (tool.inputSchema as JsonSchema | undefined)?.required ?? [];
				if (required.some(k => !Object.hasOwn(args, k)))
					throw Error('Provide all required parameters.');
				const response = await sendMcpJsonRpc({
					...request,
					sessionId: session.id,
					version: session.version,
					body: {
						jsonrpc: '2.0',
						id: nextRpcId(),
						method: 'tools/call',
						params: { name: tool.name, arguments: args }
					}
				});
				const output = (response.body as { result: typeof result }).result;
				if (backend && output?.isError && Array.isArray(output.content)) {
					const hints = new Set(session.hints);
					output.content = output.content.map(item => {
						if (item?.type !== 'text') return item;
						const targets = connectorAudiences(item.text, backend, true);
						if (!targets.size) return item;
						for (const audience of targets) hints.add(audience);
						return { type: 'text', text: 'Authorization required. Check Connectors.' };
					});
					setSession({ ...session, hints });
				}
				setResult(output);
			}
		} catch (e) {
			if (e instanceof McpSessionEnded) {
				setSession(undefined);
				choose();
				showSchema(false);
			}
			setError(e instanceof Error ? e.message : 'MCP request failed.');
		} finally {
			pending.current = null;
			setBusy(false);
		}
	}
	const response = result?.structuredContent ?? result?.content ?? result;
	const json = JSON.stringify(response, null, 2);
	return (
		<div className="page-stack managed-mcp">
			<div>Playground　/　Details</div>
			<Space wrap>
				<Button
					aria-label="Back to routes"
					shape="circle"
					icon={<ArrowLeft size={16} />}
					onClick={switchRoute}
				/>
				<h2>{route.name}</h2>
				<Tag color={session ? 'success' : 'error'}>{session ? 'Connected' : 'Disconnected'}</Tag>
				{route.gateway && <Tag>Gateway: {route.gateway}</Tag>}
				{route.port && <Tag>Port: {route.port}</Tag>}
				<Tag>1 destination</Tag>
				<Tag>MCP</Tag>
			</Space>
			<Space style={{ alignSelf: 'flex-end' }}>
				{session && (
					<Button
						disabled={busy}
						icon={<Settings size={16} />}
						onClick={() => {
							setSession(undefined);
							choose();
						}}
					>
						Connection Settings
					</Button>
				)}
				<Button onClick={switchRoute}>Switch Route</Button>
			</Space>
			{error && (
				<StatusBanner state="bad" title="MCP request failed">
					{error}
				</StatusBanner>
			)}
			{backend && session && session.hints.size > 0 && <ConnectorHints audiences={session.hints} />}
			{!session ? (
				<Panel className="page-stack">
					<h3>
						<Settings size={18} /> Connection Settings
					</h3>
					<Field label="Route Bearer Token">
						<Select
							value="custom"
							options={[{ value: 'custom', label: 'Use custom route token' }]}
						/>
					</Field>
					<Field label="Custom Bearer Token">
						<SecretInput
							disabled={busy}
							autoComplete="off"
							placeholder="Enter route token if required"
							value={token}
							onChange={e => setToken(e.target.value)}
							onPressEnter={submit}
						/>
					</Field>
					<Button type="primary" loading={busy} onClick={submit}>
						Connect
					</Button>
				</Panel>
			) : (
				<div className="managed-tools">
					<Panel>
						<h3>
							<Wrench size={17} /> Available Tools
						</h3>
						{!session.tools.length && <p>No available tools.</p>}
						{session.tools.map(t => (
							<button
								type="button"
								disabled={busy}
								aria-pressed={t === tool}
								key={t.name}
								onClick={() => choose(t)}
							>
								<strong>{t.name}</strong>
								<small>{t.description}</small>
							</button>
						))}
					</Panel>
					<Panel className="page-stack">
						{!tool ? (
							<p>Select a tool to view its parameters and run it.</p>
						) : (
							<>
								<h3>
									<Play size={17} /> {tool.name}
								</h3>
								<span>{tool.description}</span>
								<strong>→ Tool Call Request</strong>
								{schemaHasSimpleProperties(tool.inputSchema) &&
								Object.keys(tool.inputSchema.properties ?? {}).length ? (
									<ToolArgumentsForm
										schema={tool.inputSchema}
										values={values}
										onChange={setValues}
										onSubmit={submit}
									/>
								) : (
									<span>No parameters required for this tool</span>
								)}
								<div className="button-row">
									<Button onClick={() => showSchema(true)}>View Expected Schema</Button>
									<Button
										style={{ flex: 1 }}
										icon={<Play size={15} />}
										type="primary"
										loading={busy}
										onClick={submit}
									>
										Run Tool
									</Button>
								</div>
								<Modal
									open={schema}
									title="Expected Schema"
									onCancel={() => showSchema(false)}
									footer={null}
								>
									<JsonBlock value={tool.inputSchema} />
								</Modal>
								{result && (
									<>
										<div className="key-toolbar">
											<strong>
												← Tool Call Response{' '}
												<Tag color={result.isError ? 'error' : 'success'}>
													{result.isError ? 'Error' : 'Success'}
												</Tag>
											</strong>
											<Space>
												<Button
													aria-label="Download response"
													icon={<Download size={15} />}
													onClick={() =>
														downloadText(json, 'tool-response.json', 'application/json')
													}
												/>
												<CopyButton value={json} />
											</Space>
										</div>
										<JsonBlock value={response} />
									</>
								)}
							</>
						)}
					</Panel>
				</div>
			)}
		</div>
	);
}
