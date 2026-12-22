import { requestJson, requestText } from '@/api/base';
import type { BudgetStatus } from '@/api/budgetsApi';
import { requestConfigWrite } from '@/api/configApi';
import type { LocalAttachedRoute, LocalAttachedTCPRoute, LocalUIConfig } from '@/gateway-config';
import type {
	LlmConfig,
	LlmModel,
	LlmProvider,
	LlmVirtualModel,
	McpConfig,
	McpTarget,
	TrafficGateway,
	VirtualApiKey
} from '@/types';

export type ConfigResourceKind =
	| 'modelCatalog'
	| 'llm.budget'
	| 'llm.provider'
	| 'llm.model'
	| 'llm.virtualModel'
	| 'llm.apiKey'
	| 'identity.apiKey'
	| 'llm.policy'
	| 'mcp.target'
	| 'mcp.policy'
	| 'llm.settings'
	| 'mcp.settings'
	| 'traffic.policy'
	| 'traffic.gateway'
	| 'traffic.route'
	| 'traffic.tcpRoute'
	| 'ui.policy'
	| 'ui.settings'
	| 'frontend.policy';

export type PolicyResourceKind = Extract<ConfigResourceKind, `${string}.policy`>;

export type LlmSettingsResource = Pick<LlmConfig, 'gateways' | 'port' | 'tls'>;
export type UiSettingsResource = Pick<LocalUIConfig, 'clientSetup'>;
/** An MCP target; `endpoint` is the path of the endpoint it is served in. */
export type McpTargetResource = McpTarget & { endpoint?: string };
export type McpSettingsResource = Partial<Omit<McpConfig, 'targets' | 'policies' | 'endpoints'>> & {
	/** Endpoint path the settings apply to; the shared settings when unset. */
	endpoint?: string;
};
export type TrafficGatewayResource = TrafficGateway & { name: string };
export type TrafficRouteResource = LocalAttachedRoute & { name: string };
export type TrafficTcpRouteResource = LocalAttachedTCPRoute & { name: string };

export interface BudgetEntry {
	name: string;
	subject?: Record<string, string>;
	limit: { amount: string; unit: 'USD' | 'Tokens' };
	window?: {
		rolling?: string;
		unit?: 'Day' | 'Week' | 'Month' | 'Year';
		alignment?: 'Calendar' | 'Fixed';
		timeZone?: string;
	};
	onBudgetExceeded: 'Audit' | 'Block' | 'Degrade';
}

export type ConfigResourceValue<K extends ConfigResourceKind> = K extends 'llm.budget'
	? BudgetEntry | { budgets: BudgetEntry[] }
	: K extends 'modelCatalog'
		? { base?: unknown; custom?: unknown }
		: K extends 'llm.settings'
			? LlmSettingsResource
			: K extends 'ui.settings'
				? UiSettingsResource
				: K extends 'llm.provider'
					? LlmProvider
					: K extends 'llm.model'
						? LlmModel
						: K extends 'llm.virtualModel'
							? LlmVirtualModel
							: K extends 'llm.apiKey' | 'identity.apiKey'
								? VirtualApiKey
								: K extends 'mcp.target'
									? McpTargetResource
									: K extends 'mcp.settings'
										? McpSettingsResource
										: K extends 'traffic.gateway'
											? TrafficGatewayResource
											: K extends 'traffic.route'
												? TrafficRouteResource
												: K extends 'traffic.tcpRoute'
													? TrafficTcpRouteResource
													: K extends PolicyResourceKind
														? unknown
														: never;

export interface ConfigResource<K extends ConfigResourceKind = ConfigResourceKind> {
	kind: K;
	id: string;
	uid?: string;
	resourceVersion?: string;
	playgroundPaths?: string[];
	partial?: boolean;
	enforced?: 'True' | 'False' | 'Unknown';
	reason?: string;
	budgetStatus?: BudgetStatus;
	cluster?: string;
	namespace?: string;
	apiVersion?: string;
	resourceKind?: string;
	value: ConfigResourceValue<K>;
	source: 'file' | 'database' | 'managed';
	revision?: number;
	createdAt?: string;
	updatedAt?: string;
}

export interface ConfigResourcesResponse<K extends ConfigResourceKind = ConfigResourceKind> {
	resources: ConfigResource<K>[];
	partial?: boolean;
}

/** The shared (`default`) settings from the file and the database; file fields win. */
export function settingsBySource<K extends 'llm.settings' | 'mcp.settings' | 'ui.settings'>(
	resources: ConfigResource<K>[] | undefined
) {
	const shared = (resources ?? []).filter(resource => resource.id === 'default');
	const file = shared.find(resource => resource.source === 'file')?.value;
	const database = shared.find(resource => resource.source === 'database')?.value;
	return { file, merged: { ...database, ...file } as ConfigResourceValue<K> };
}

export function listConfigResources() {
	return requestJson<ConfigResourcesResponse>('/api/config/resources');
}

export function listConfigResourcesByKind<K extends ConfigResourceKind>(kind: K) {
	const path = `/api/config/resources/${encodeURIComponent(kind)}`;
	if (kind === 'llm.budget') {
		// Preserve literal nanodollars and 64-bit integers in the presentation model.
		return requestText(path).then(
			(text): ConfigResourcesResponse<K> =>
				JSON.parse(text, (key: string, value: unknown, context?: { source: string }) =>
					key === 'amount' && typeof value === 'number'
						? (context?.source ?? (Number.isSafeInteger(value) ? String(value) : '—'))
						: value
				)
		);
	}
	return requestJson<ConfigResourcesResponse<K>>(path);
}

/** Creates or replaces resources. With `createOnly`, an existing one fails with 409. */
export function putConfigResources<K extends ConfigResourceKind>(
	kind: K,
	resources: ConfigResourceValue<K>[],
	createOnly = false
) {
	return requestConfigWrite<ConfigResourcesResponse<K>>(
		`/api/config/resources/${encodeURIComponent(kind)}`,
		{
			method: 'PUT',
			headers: createOnly ? { 'If-None-Match': '*' } : undefined,
			body: JSON.stringify({
				resources: resources.map(value => ({ value }))
			})
		}
	);
}

/** Headers of an item write. `revision` is sent as `If-Match`; a stale one fails with 412. */
function itemWriteHeaders(revision: number | undefined) {
	const headers: Record<string, string> = { 'Content-Type': 'application/json' };
	if (revision !== undefined) headers['If-Match'] = String(revision);
	return headers;
}

export function updateConfigResource<K extends ConfigResourceKind>(
	kind: K,
	id: string,
	value: ConfigResourceValue<K>,
	revision?: number
) {
	return requestConfigWrite<ConfigResourcesResponse<K>>(
		`/api/config/resources/${encodeURIComponent(kind)}/${encodeURIComponent(id)}`,
		{
			method: 'PUT',
			headers: itemWriteHeaders(revision),
			body: JSON.stringify({ value })
		}
	);
}

export function deleteConfigResource(kind: ConfigResourceKind, id: string, revision?: number) {
	return requestConfigWrite<{ status: string; message: string }>(
		`/api/config/resources/${encodeURIComponent(kind)}/${encodeURIComponent(id)}`,
		{ method: 'DELETE', headers: itemWriteHeaders(revision) }
	);
}
