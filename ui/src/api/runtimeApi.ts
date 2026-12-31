import { requestJson } from '@/api/base';
import type { Session } from '@/api/governance';

export interface RuntimeUser {
	/** Identity resolved by config.standardAttributes.user, including its default mapping. */
	subject: string | null;
	/** Optional profile details from validated JWT claims. */
	name: string | null;
	email: string | null;
	/** True only for a validated browser session with logout available. */
	canLogout: boolean;
}

export interface ClientOAuthDefaults {
	issuer?: string;
	clientId?: string;
	scopes?: string[];
	authorizationUrl?: string;
	tokenUrl?: string;
}

export interface RuntimeInfo {
	user?: RuntimeUser | null;
	modelHints?: ModelHints;
	build: {
		version: string;
		gitRevision: string;
		rustVersion: string;
		buildProfile: string;
		buildTarget: string;
	};
	ui: {
		metering?: boolean;
		auditArchive?: boolean;
		fleet?: { name: string; gateway: string };
		directorySubject?: string;
		mappingSubject?: string;
		access?: {
			subject: string | null;
			platformAdmin: boolean;
			audit?: boolean;
			auditExport?: boolean;
			auditDelete?: boolean;
			ownLogs?: boolean;
			ownBudgets?: boolean;
		};
		clientSetup?: {
			llm?: { baseUrl?: string; oauth?: ClientOAuthDefaults };
			mcp?: { baseUrl?: string };
		};
		gatewayMode: 'standalone' | 'xds' | 'managed';
		governance?: Session;
		features?: {
			telemetry?: boolean;
			logAccess?: {
				tracePayloads?: boolean;
				stream?: boolean;
				logs: boolean;
				analytics: boolean;
				settings: boolean;
				ownLogs: boolean;
				ownAnalytics: boolean;
			};
			dimensions?: boolean;
			catalog?: boolean;
			costManagement?: boolean;
			costManagementWrites?: boolean;
			keyAccess?: {
				user: string | null;
				viewGlobal: boolean;
				viewLlm: boolean;
				createGlobal: boolean;
				createLlm: boolean;
			};
			budgetDatabase?: boolean;
			playground?: boolean;
			connectors?: boolean;
			playgroundRoutes?: boolean;
			configuration?: boolean;
			spend?: boolean;
			quotaRequests?: boolean;
		};
		configStoreMode: 'file' | 'hybrid' | 'readOnly';
		configReadOnly?: boolean;
		fileReadOnly?: boolean;
	};
	/** Summary of the last successfully loaded local config. */
	config?: {
		llm: boolean;
		mcp: boolean;
		/** Whether the config has a ui section. */
		ui: boolean;
		traffic: boolean;
		binds: boolean;
		/** Whether config.database is set. */
		database: boolean;
		/** Where the browser reaches each surface. A surface the config does not set has none. */
		endpoints: {
			llm?: RuntimeEndpoint;
			mcp?: RuntimeEndpoint;
		};
	};
	/** Standalone config reload state; mirrors the config_synchronized metric. */
	configReload: {
		/** Snapshot applied on this instance. Other replicas may still be reloading. */
		appliedDatabaseGeneration?: number;
		/** False when the most recent reload failed and the runtime kept the previous config. */
		synchronized: boolean;
		/** Error of the most recent failed reload, if any. */
		lastError: string | null;
	};
}

export type RuntimeEndpoint =
	// Served by the listener that serves the UI, below ui.basePath.
	| { kind: 'sameOrigin'; basePath: string; port: number }
	// Served on another port of the host the UI was loaded from.
	| { kind: 'listener'; port: number; scheme: 'http' | 'https' };

export function getRuntimeInfo() {
	return requestJson<RuntimeInfo>('/api/runtime');
}

export interface ModelHints {
	apiKeyEnvVars: string[];
	clouds: {
		aws: { credentials: boolean; region?: string };
		gcp: { credentials: boolean; project?: string; location?: string };
		azure: { credentials: boolean };
	};
}

export function canCompose(ui?: RuntimeInfo['ui']) {
	return (
		ui?.gatewayMode === 'managed' &&
		['traffic.gateway', 'traffic.route', 'traffic.policy', 'llm.provider'].every(k =>
			ui.governance?.permissions[k]?.includes('list')
		)
	);
}
