import { Link, Outlet, useRouterState } from '@tanstack/react-router';
import { Descriptions, Flex, Menu, Tag } from 'antd';

import { PageHeader, Panel } from '@/components/Primitives';
import { useRuntimeInfo } from '@/hooks';
import { canConfigure } from '@/navigation';

export const settingsTabs = [
	{ to: '/settings/ui', label: 'UI' },
	{ to: '/settings/client-setup', label: 'Client defaults' },
	{ to: '/settings/observability', label: 'Observability' },
	{ to: '/settings/about', label: 'About' }
] as const;

export function SettingsLayout() {
	const pathname = useRouterState({ select: state => state.location.pathname });
	const runtime = useRuntimeInfo().data;
	const cfg = runtime?.config;
	const ui = runtime?.ui;
	const session = ui?.governance;
	const editors = !!cfg && !!ui && canConfigure(ui);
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
						ui?.features?.telemetry === false || ui?.features?.logAccess?.logs === false ? (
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
				children:
					ui?.features?.configuration === false
						? 'Externally managed'
						: ui?.fleet
							? 'Managed by Fleet'
							: 'Read only'
			},
			{
				key: 'account',
				label: 'Account',
				children: runtime?.user?.name || runtime?.user?.email || runtime?.user?.subject || 'Local'
			},
			...(session
				? [
						{ key: 'scope', label: 'Namespace', children: session.namespace },
						{
							key: 'grants',
							label: 'Permissions',
							children: (
								<Flex wrap gap={4}>
									{Object.keys(session.permissions)
										.sort()
										.map(k => (
											<Tag key={k}>{k}</Tag>
										))}
								</Flex>
							)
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
				{editors && ui?.configStoreMode && active?.to === '/settings/ui' && (
					<small className="muted">Configuration storage · {ui.configStoreMode}</small>
				)}
				{editors ? (
					<Outlet />
				) : (
					<>
						<PageHeader title={active?.label ?? 'Settings'} />
						<Panel>
							<Descriptions column={1} size="small" items={details()} />
						</Panel>
					</>
				)}
			</div>
		</div>
	);
}
