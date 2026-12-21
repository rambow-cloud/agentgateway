import { Link, Outlet, useRouterState } from '@tanstack/react-router';
import { Descriptions, Menu, Tag } from 'antd';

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
	const tabs = editors
		? [
				...settingsTabs,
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
		: [settingsTabs[0]];
	const active = tabs.find(tab => pathname.endsWith(tab.to));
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
							children: tabs.map(tab => ({
								key: tab.to,
								label: <Link to={tab.to}>{tab.label}</Link>
							}))
						}
					]}
				/>
			</nav>
			<div className="settings-content">
				<PageHeader title="Settings" />
				<Panel>
					<Descriptions
						column={1}
						size="small"
						items={[
							{
								key: 'store',
								label: 'Configuration',
								children: editors ? ui?.configStoreMode : 'Externally managed'
							},
							{ key: 'account', label: 'Account', children: runtime?.user?.subject ?? 'Local' },
							{
								key: 'endpoint',
								label: 'Gateway URL',
								children: ui?.clientSetup?.llm?.baseUrl ?? 'Default'
							},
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
						]}
					/>
				</Panel>
				{editors && <Outlet />}
			</div>
		</div>
	);
}
