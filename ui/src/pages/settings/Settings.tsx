import { Link, Outlet, useRouterState } from '@tanstack/react-router';
import { Descriptions, Menu, Space, Tag } from 'antd';

import { PageHeader, Panel } from '@/components/Primitives';
import { useRuntimeInfo } from '@/hooks';

export const settingsTabs = [
	{ to: '/settings/ui', label: 'UI' },
	{ to: '/settings/client-setup', label: 'Client Setup' },
	{ to: '/settings/observability', label: 'Observability' }
] as const;

export function SettingsLayout() {
	const pathname = useRouterState({ select: state => state.location.pathname });
	const runtime = useRuntimeInfo().data;
	const cfg = runtime?.config;
	const ui = runtime?.ui;
	const session = ui?.governance;
	const editors = ui?.features?.configuration !== false;
	const shortcuts = editors
		? [
				...(ui?.access?.audit ? [{ to: '/access/audit', label: 'Audit log' }] : []),
				{ to: '/access/authentication', label: 'Authentication' },
				{ to: '/raw-config', label: 'Raw Configuration' },
				{ to: '/cel', label: 'CEL Playground' },
				...(cfg?.llm
					? [
							{ to: '/llm/models', label: 'LLM Models' },
							{ to: '/llm/policies', label: 'LLM Policies' },
							{ to: '/llm/guardrails', label: 'Guardrails' },
							{ to: '/llm/analytics', label: 'Analytics' }
						]
					: [{ to: '/llm/get-started', label: 'Set up LLM' }]),
				...(cfg?.mcp
					? [
							{ to: '/mcp/servers', label: 'MCP Servers' },
							{ to: '/mcp/policies', label: 'MCP Policies' },
							{ to: '/mcp/playground', label: 'MCP Playground' }
						]
					: [{ to: '/mcp/get-started', label: 'Set up MCP' }]),
				...(cfg?.traffic
					? [
							{ to: '/traffic/gateways', label: 'Traffic Gateways' },
							...(cfg.binds ? [{ to: '/traffic/listeners', label: 'Listeners' }] : []),
							{ to: '/traffic/routes', label: 'Traffic Routes' }
						]
					: [{ to: '/traffic/get-started', label: 'Set up Traffic' }])
			]
		: [];
	const active = settingsTabs.find(tab => pathname.endsWith(tab.to));
	function details() {
		if (active?.to === '/settings/client-setup')
			return (['llm', 'mcp'] as const).map(key => ({
				key,
				label: `${key.toUpperCase()} endpoint`,
				children:
					ui?.clientSetup?.[key]?.baseUrl ??
					(cfg?.endpoints[key] ? 'Gateway listener' : 'Not configured')
			}));
		if (active?.to === '/settings/observability')
			return [
				{
					key: 'logs',
					label: 'Request logs',
					children:
						ui?.features?.telemetry === false ? (
							'No source configured'
						) : (
							<Link to="/llm/logs" search={{ view: 'requests' }}>
								View logs
							</Link>
						)
				},
				{
					key: 'metering',
					label: 'Metering',
					children: ui?.metering ? <Link to="/accounting">View usage</Link> : 'Not configured'
				}
			];
		return [
			{
				key: 'store',
				label: 'Configuration',
				children: editors ? ui?.configStoreMode : 'Externally managed'
			},
			{ key: 'account', label: 'Account', children: runtime?.user?.subject ?? 'Local' },
			...(session
				? [
						{ key: 'scope', label: 'Namespace', children: session.namespace },
						{
							key: 'grants',
							label: 'Permissions',
							children: Object.keys(session.permissions)
								.sort()
								.map(k => <Tag key={k}>{k}</Tag>)
						}
					]
				: [])
		];
	}
	return (
		<div className="settings-layout">
			<nav className="settings-nav nav-list" aria-label="Settings">
				<Menu
					mode="inline"
					inlineIndent={9}
					selectedKeys={active ? [active.to] : []}
					items={[
						{
							type: 'group',
							key: 'settings',
							label: 'Settings',
							children: settingsTabs.map(tab => ({
								key: tab.to,
								label: <Link to={tab.to}>{tab.label}</Link>
							}))
						}
					]}
				/>
			</nav>
			<div className="settings-content page-stack">
				<PageHeader title="Settings" />
				<Panel>
					<Descriptions column={1} size="small" items={details()} />
				</Panel>
				{shortcuts.length > 0 && (
					<Panel>
						<Space wrap size="middle" className="configuration-links">
							{shortcuts.map(item => (
								<Link key={item.to} to={item.to}>
									{item.label}
								</Link>
							))}
						</Space>
					</Panel>
				)}
				{editors && <Outlet />}
			</div>
		</div>
	);
}
