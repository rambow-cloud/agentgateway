import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
	createRootRoute,
	createRoute,
	createRouter,
	RouterProvider,
	redirect
} from '@tanstack/react-router';
import React from 'react';
import { createRoot } from 'react-dom/client';

import { routerBasePath } from '@/basePath';
import { registerPreload } from '@/components/lazyEditor';
import { StatusBanner } from '@/components/Primitives';
import { Shell } from '@/components/Shell';
import { useRuntimeInfo } from '@/hooks';
import { AccessPage } from '@/pages/Access';
import { AccountingPage } from '@/pages/Accounting';
import { AuditPage } from '@/pages/Audit';
import { CelPage } from '@/pages/Cel';
import { ClientSetupPage } from '@/pages/ClientSetup';
import { ComposablePage } from '@/pages/Composable';
import { ConnectorsPage } from '@/pages/Connectors';
import { CostsPage } from '@/pages/Costs';
import { DimensionsPage } from '@/pages/Dimensions';
import { FleetPage } from '@/pages/Fleet';
import { LlmGetStartedPage, McpGetStartedPage, TrafficGetStartedPage } from '@/pages/GetStarted';
import { GuardrailsPage } from '@/pages/Guardrails';
import { HomePage } from '@/pages/Home';
import { InventoryPage, InventoryPolicies } from '@/pages/Inventory';
import { KeysPage } from '@/pages/Keys';
import { LoginPage } from '@/pages/Login';
import { AnalyticsPage, LogsPage } from '@/pages/Logs';
import { McpPlaygroundPage } from '@/pages/McpPlayground';
import { McpServersPage } from '@/pages/McpServers';
import { ModelsPage, ProvidersPage } from '@/pages/Models';
import { PlaygroundPage } from '@/pages/Playground';
import { McpPoliciesPage, PoliciesPage } from '@/pages/Policies';
import { AboutSettingsPage } from '@/pages/settings/About';
import { AuthenticationSettingsPage } from '@/pages/settings/AuthenticationSettings';
import { ClientSetupSettingsPage } from '@/pages/settings/ClientSetupSettings';
import { ObservabilitySettingsPage } from '@/pages/settings/ObservabilitySettings';
import { SettingsLayout, settingsTabs } from '@/pages/settings/Settings';
import { UiSettingsPage } from '@/pages/settings/UiSettings';
import { TrafficGatewaysPage } from '@/pages/TrafficGateways';
import { TrafficListenersPage } from '@/pages/TrafficListeners';
import { TrafficRoutesPage } from '@/pages/TrafficRoutes';
import { ThemeProvider } from '@/theme';
import '@fontsource/geist-sans/latin-400.css';
import '@fontsource/geist-sans/latin-500.css';
import '@fontsource/geist-sans/latin-600.css';
import '@fontsource/geist-sans/latin-700.css';
import '@/styles.css';
import '@/styles/analytics.css';

const loadRawConfigPage = () => import('@/pages/RawConfig');
// Loading the page module registers its editor, so preloading it preloads the editor too.
registerPreload(loadRawConfigPage);
const LazyRawConfigPage = React.lazy(() =>
	loadRawConfigPage().then(module => ({
		default: module.RawConfigPage
	}))
);

function configurationPage(Page: React.ComponentType) {
	return function ConfigurationPage() {
		const ui = useRuntimeInfo().data?.ui;
		if (ui?.features?.configuration === false)
			return (
				<StatusBanner state="info" title="Configuration is managed externally">
					Use Inventory to inspect the resources available to your account.
				</StatusBanner>
			);
		return <Page />;
	};
}

const rootRoute = createRootRoute();

// Keep login outside Shell so it does not fetch protected application data.
const loginRoute = createRoute({
	getParentRoute: () => rootRoute,
	path: '/login',
	component: LoginPage
});

const appRoute = createRoute({
	getParentRoute: () => rootRoute,
	id: 'app',
	component: Shell
});

const indexRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/',
	component: HomePage
});

const inventorySearch = (
	params: Record<string, unknown>
): Partial<Record<'cluster' | 'namespace' | 'resource' | 'q', string>> =>
	Object.fromEntries(
		Object.entries(params).filter(
			([k, v]) => ['cluster', 'namespace', 'resource', 'q'].includes(k) && typeof v === 'string'
		)
	);

const dumpPoliciesRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/traffic/policies',
	validateSearch: inventorySearch,
	component: InventoryPolicies
});

const inventoryRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/inventory/$collection',
	validateSearch: inventorySearch,
	component: InventoryPage
});

const modelsRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/llm/models',
	component: configurationPage(ModelsPage)
});

const llmGetStartedRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/llm/get-started',
	component: configurationPage(LlmGetStartedPage)
});

const providersRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/llm/providers',
	component: configurationPage(ProvidersPage),
	beforeLoad: ({ location }) => {
		const provider = new URLSearchParams(location.searchStr).get('provider');
		if (provider)
			throw redirect({
				to: '/llm/providers',
				replace: true,
				search: {},
				hash: provider === 'new' ? 'add=provider' : 'provider=' + encodeURIComponent(provider)
			});
	}
});

const composableRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/composable-mcp',
	component: ComposablePage
});

const connectorsRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/connectors',
	validateSearch: (search: Record<string, unknown>): { audience?: string } =>
		typeof search.audience === 'string' ? { audience: search.audience } : {},
	component: ConnectorsPage
});

const logsRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/llm/logs',
	component: LogsPage
});

const analyticsRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/llm/analytics',
	component: AnalyticsPage
});

const policiesRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/llm/policies',
	component: configurationPage(PoliciesPage)
});

const guardrailsRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/llm/guardrails',
	component: configurationPage(GuardrailsPage)
});

const ledgerRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/accounting',
	component: AccountingPage
});
const dimensionsRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/llm/dimensions',
	component: DimensionsPage
});
const costsRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/llm/costs',
	component: CostsPage
});

const legacyKeysRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/llm/keys',
	beforeLoad: () => {
		throw redirect({ to: '/access/api-keys', replace: true });
	}
});
const fleetRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/fleet',
	component: FleetPage
});
const auditRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/access/audit',
	component: AuditPage
});
const directoryRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/access/directory',
	component: AccessPage
});
const keysRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/access/api-keys',
	component: KeysPage
});

const playgroundRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/llm/playground',
	validateSearch: (
		s: Record<string, unknown>
	): { mcp?: string; chat?: string; model?: string; specificModel?: string } => ({
		model: typeof s.model === 'string' ? s.model : undefined,
		specificModel: typeof s.specificModel === 'string' ? s.specificModel : undefined,
		mcp: typeof s.mcp === 'string' ? s.mcp : undefined,
		chat: typeof s.chat === 'string' ? s.chat : undefined
	}),
	component: PlaygroundPage
});

const clientSetupRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/access/client-setup',
	component: ClientSetupPage
});
const legacyClientSetupRoutes = ['/llm/client-setup', '/mcp/client-setup'].map(path =>
	createRoute({
		getParentRoute: () => appRoute,
		path,
		beforeLoad: () => {
			throw redirect({ to: '/access/client-setup', replace: true });
		}
	})
);

const mcpServersRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/mcp/servers',
	component: configurationPage(McpServersPage)
});

const mcpPoliciesRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/mcp/policies',
	component: configurationPage(McpPoliciesPage)
});

const mcpGetStartedRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/mcp/get-started',
	component: configurationPage(McpGetStartedPage)
});

const mcpPlaygroundRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/mcp/playground',
	component: configurationPage(McpPlaygroundPage)
});

const trafficListenersRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/traffic/listeners',
	component: configurationPage(TrafficListenersPage)
});

const trafficGatewaysRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/traffic/gateways',
	component: configurationPage(TrafficGatewaysPage)
});

const trafficGetStartedRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/traffic/get-started',
	component: configurationPage(TrafficGetStartedPage)
});

const trafficRoutesRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/traffic/routes',
	component: configurationPage(TrafficRoutesPage)
});

const celRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/cel',
	component: configurationPage(CelPage)
});

const rawConfigRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/raw-config',
	component: configurationPage(RawConfigRoute)
});

const settingsRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/settings',
	component: SettingsLayout
});

const settingsIndexRoute = createRoute({
	getParentRoute: () => settingsRoute,
	path: '/',
	beforeLoad: () => {
		throw redirect({ to: settingsTabs[0].to, replace: true });
	}
});

const authenticationSettingsRoute = createRoute({
	getParentRoute: () => appRoute,
	path: '/access/authentication',
	component: configurationPage(AuthenticationSettingsPage)
});

const uiSettingsRoute = createRoute({
	getParentRoute: () => settingsRoute,
	path: '/ui',
	component: UiSettingsPage
});

const clientSetupSettingsRoute = createRoute({
	getParentRoute: () => settingsRoute,
	path: '/client-setup',
	component: ClientSetupSettingsPage
});

const observabilitySettingsRoute = createRoute({
	getParentRoute: () => settingsRoute,
	path: '/observability',
	component: ObservabilitySettingsPage
});

const aboutSettingsRoute = createRoute({
	getParentRoute: () => settingsRoute,
	path: '/about',
	component: AboutSettingsPage
});

function RawConfigRoute() {
	const runtime = useRuntimeInfo().data;
	if (!runtime?.config && runtime?.ui.gatewayMode !== 'xds')
		return <StatusBanner state="info" title="Configuration unavailable" />;
	return (
		<React.Suspense
			fallback={
				<div className="page-stack">
					<p className="muted-copy">Loading raw configuration...</p>
				</div>
			}
		>
			<LazyRawConfigPage />
		</React.Suspense>
	);
}

const router = createRouter({
	basepath: routerBasePath(),
	routeTree: rootRoute.addChildren([
		loginRoute,
		appRoute.addChildren([
			indexRoute,
			inventoryRoute,
			dumpPoliciesRoute,
			llmGetStartedRoute,
			modelsRoute,
			providersRoute,
			policiesRoute,
			guardrailsRoute,
			ledgerRoute,
			costsRoute,
			dimensionsRoute,
			logsRoute,
			composableRoute,
			connectorsRoute,
			analyticsRoute,
			legacyKeysRoute,
			directoryRoute,
			fleetRoute,
			auditRoute,
			keysRoute,
			playgroundRoute,
			clientSetupRoute,
			mcpGetStartedRoute,
			mcpServersRoute,
			mcpPoliciesRoute,
			...legacyClientSetupRoutes,
			mcpPlaygroundRoute,
			trafficGetStartedRoute,
			trafficGatewaysRoute,
			trafficListenersRoute,
			trafficRoutesRoute,
			celRoute,
			authenticationSettingsRoute,
			settingsRoute.addChildren([
				settingsIndexRoute,
				uiSettingsRoute,
				clientSetupSettingsRoute,
				observabilitySettingsRoute,
				aboutSettingsRoute
			]),
			rawConfigRoute
		])
	])
});

declare module '@tanstack/react-router' {
	interface Register {
		router: typeof router;
	}
}

const queryClient = new QueryClient({
	defaultOptions: {
		queries: {
			staleTime: 5_000,
			refetchOnWindowFocus: false
		}
	}
});

const rootElement = document.getElementById('root');
if (!rootElement) throw new Error('Missing root element');
createRoot(rootElement).render(
	<React.StrictMode>
		<QueryClientProvider client={queryClient}>
			<ThemeProvider>
				<RouterProvider router={router} />
			</ThemeProvider>
		</QueryClientProvider>
	</React.StrictMode>
);
