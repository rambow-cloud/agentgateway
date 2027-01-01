import { Link, Navigate, Outlet, useNavigate, useRouterState } from '@tanstack/react-router';
import { Button, Dropdown, Layout, Menu, type MenuProps } from 'antd';
import {
	BarChart3,
	Bolt,
	Bot,
	Boxes,
	Braces,
	Building2,
	Cable,
	ChevronDown,
	Coins,
	FileCode,
	GitFork,
	Globe,
	Home,
	KeyRound,
	ListTree,
	LogOut,
	Menu as MenuIcon,
	MessageSquarePlus,
	Moon,
	Network,
	PanelLeft,
	Play,
	Plug,
	Route,
	ScrollText,
	Server,
	Shield,
	ShieldCheck,
	SlidersHorizontal,
	Sun,
	UserRound
} from 'lucide-react';
import { useEffect, useRef, useState } from 'react';

import { apiBase } from '@/api/base';
import type { RuntimeInfo, RuntimeUser } from '@/api/runtimeApi';
import { canCompose } from '@/api/runtimeApi';
import logoDark from '@/assets/agw-dark.svg';
import logoLight from '@/assets/agw-light.svg';
import { preloadEditors } from '@/components/lazyEditor';
import { StatusBanner, Tooltip, useDismissiblePopover } from '@/components/Primitives';
import { useRuntimeInfo } from '@/hooks';
import { canConfigure, showCosts, showKeys } from '@/navigation';
import { collections } from '@/pages/Inventory';
import { productVersion } from '@/productVersion';
import { useTheme } from '@/theme';

type NavItemConfig = {
	to: string;
	label: string;
	icon: React.ComponentType<{ size?: number }>;
	heading?: boolean;
	configure?: string;
};

const project = 'https://github.com/rambow-cloud/agentgateway';
function projectLinks(managed: boolean) {
	return [
		{ label: 'Project on GitHub', href: project, icon: GitFork },
		{
			label: 'Deployment documentation',
			href: project + '/blob/dev/deploy/enterprise/' + (managed ? 'KUBERNETES.md' : 'README.md'),
			icon: Globe
		},
		{
			label: 'Public feedback · omit private data',
			href: project + '/issues/new',
			icon: MessageSquarePlus
		},
		{
			label: 'Upstream agentgateway',
			href: 'https://github.com/agentgateway/agentgateway',
			icon: GitFork
		}
	];
}

// Module level, so remounts and StrictMode log the version once per page load.
let versionLogged = false;

export function Shell() {
	const router = useRouterState();

	const runtime = useRuntimeInfo({ watchAccess: true });
	const navigate = useNavigate({ from: '/inventory/$collection' });
	const subject = runtime.data?.ui.access?.subject ?? runtime.data?.user?.subject;
	const previous = useRef(subject);
	useEffect(() => {
		if (
			previous.current !== undefined &&
			previous.current !== subject &&
			router.location.pathname.startsWith('/inventory/')
		) {
			void navigate({ search: {}, replace: true });
		}
		previous.current = subject;
	}, [navigate, subject, router.location.pathname]);

	const dumpMode = runtime.data?.ui.gatewayMode === 'xds';
	const build = runtime.data?.build;
	const version = build ? productVersion(build.version, build.gitRevision) : null;
	const logLine = version?.logLine;
	useEffect(preloadEditors, []);
	useEffect(() => {
		if (!logLine || versionLogged) return;
		versionLogged = true;
		console.info(logLine);
	}, [logLine]);
	const access = runtime.data?.ui.access;
	const restricted =
		access &&
		!access.platformAdmin &&
		router.location.pathname !== '/access/directory' &&
		!(access.audit && router.location.pathname === '/access/audit');
	const navGroups =
		runtime.data && !runtime.isError ? navigationGroups(runtime.data, dumpMode) : [];
	return (
		<AppLayout
			managed={runtime.data?.ui.gatewayMode === 'managed'}
			navGroups={navGroups}
			user={runtime.isError ? undefined : runtime.data?.user}
			build={build}
		>
			{runtime.data?.configReload && !runtime.data.configReload.synchronized && (
				<StatusBanner state="warn" title="Configuration reload failed">
					The last configuration reload was rejected, so the gateway is still running the previous
					configuration. Fix the configuration and save it to retry.
				</StatusBanner>
			)}
			{runtime.data?.ui.configReadOnly && (
				<StatusBanner state="info" title="Read-only mode">
					The UI is configured as read-only. Editing is disabled.
				</StatusBanner>
			)}
			{runtime.isError ? (
				<StatusBanner state="bad" title="Unable to verify access">
					{runtime.error.message}
				</StatusBanner>
			) : runtime.isPending ? null : restricted ? (
				<Navigate to="/access/directory" replace />
			) : (
				<Outlet
					key={JSON.stringify([
						runtime.data.user?.subject,
						runtime.data.ui.access,
						runtime.data.ui.governance,
						runtime.data.ui.features?.keyAccess,
						runtime.data.ui.features?.logAccess,
						runtime.data.ui.directorySubject,
						runtime.data.ui.mappingSubject
					])}
				/>
			)}
		</AppLayout>
	);
}

function AppLayout({
	managed,
	navGroups,
	user,
	build,
	children
}: {
	managed: boolean;
	navGroups: ReadonlyArray<{ title: string; items: readonly NavItemConfig[] }>;
	user?: RuntimeUser | null;
	build?: RuntimeInfo['build'];
	children: React.ReactNode;
}) {
	const router = useRouterState();
	const navigate = useNavigate();
	const { theme, toggleTheme } = useTheme();
	const [collapsed, setCollapsed] = useState(false);
	const version = build ? productVersion(build.version, build.gitRevision) : null;
	const nav = navGroups.flatMap(group => group.items);
	const path = router.location.pathname;
	const matchedNav = nav.find(
		item => path === item.to || (item.to === '/settings' && path.startsWith('/settings/'))
	);
	const parent = collections.find(item => item.configure === path);
	const owner = matchedNav ?? nav.find(item => item.to === '/inventory/' + parent?.key);
	const title = matchedNav?.label ?? (owner ? 'Configure ' + owner.label : 'Unavailable');
	const CurrentIcon = owner?.icon ?? MenuIcon;
	const selectedKeys = owner ? [owner.to] : [];
	const primary = useRef<HTMLElement>(null);
	useEffect(() => {
		if (!collapsed && owner?.to)
			primary.current
				?.querySelector('.ant-menu-item-selected')
				?.scrollIntoView({ block: 'nearest' });
	}, [collapsed, owner?.to]);
	const menuItems: MenuProps['items'] = navGroups.map(group => ({
		type: 'group',
		key: group.title || 'primary',
		label: group.title || undefined,
		children: group.items.map(item => {
			const Icon = item.icon;
			return {
				key: item.to,
				icon: <Icon size={17} />,
				label: <Link to={item.to}>{item.label}</Link>
			};
		})
	}));
	// Keyboard Enter lands on the item, not its Link; a clicked Link has already navigated.
	const onNavClick: MenuProps['onClick'] = ({ key, domEvent }) => {
		if (!(domEvent.target as Element).closest('a')) navigate({ to: key });
	};

	return (
		<Layout className={collapsed ? 'app-shell sidebar-collapsed' : 'app-shell'}>
			<aside className="sidebar" id="app-sidebar">
				<div className="brand">
					<Link to="/" aria-label="agentgateway home">
						<img className="brand-logo brand-logo-light" src={logoLight} alt="agentgateway" />
						<img className="brand-logo brand-logo-dark" src={logoDark} alt="agentgateway" />
					</Link>
					{version ? (
						<Link
							to="/settings/about"
							className="brand-version"
							title={version.tag ? `Version: ${version.tag}` : `Commit: ${version.commit} (local)`}
						>
							{version.value}
						</Link>
					) : (
						<span className="brand-version" />
					)}
				</div>
				<nav ref={primary} className="nav-list" aria-label="Primary">
					<Menu
						mode="inline"
						inlineIndent={9}
						items={menuItems}
						selectedKeys={selectedKeys}
						onClick={onNavClick}
					/>
				</nav>
				<div className="mobile-nav">
					<Dropdown
						transitionName=""
						trigger={['click']}
						menu={{ items: menuItems, selectedKeys, onClick: onNavClick }}
						classNames={{ root: 'mobile-nav-menu' }}
					>
						<Button type="text" className="mobile-nav-trigger" icon={<MenuIcon size={17} />}>
							<CurrentIcon size={16} />
							<span>{title}</span>
						</Button>
					</Dropdown>
				</div>
				{user && <UserMenu user={user} />}
				<div className="sidebar-links">
					{projectLinks(managed).map(link => {
						const Icon = link.icon;
						return (
							<Tooltip content={link.label} key={link.href} side="top">
								<Button
									type="text"
									href={link.href}
									target="_blank"
									rel="noreferrer"
									aria-label={link.label}
									icon={<Icon size={17} />}
								/>
							</Tooltip>
						);
					})}
					<Tooltip content="Toggle theme">
						<Button
							type="text"
							aria-label="Toggle theme"
							onClick={toggleTheme}
							icon={theme === 'dark' ? <Sun size={18} /> : <Moon size={18} />}
						/>
					</Tooltip>
				</div>
			</aside>
			<Layout className="main-area">
				<header className="section-bar">
					<Button
						type="text"
						icon={<PanelLeft size={17} />}
						aria-label={collapsed ? 'Expand sidebar' : 'Collapse sidebar'}
						aria-expanded={!collapsed}
						aria-controls="app-sidebar"
						onClick={() => setCollapsed(!collapsed)}
					/>
					{matchedNav?.heading ? <h1>{matchedNav.label}</h1> : owner && <span>{title}</span>}
					{matchedNav?.configure && !router.location.search.resource && (
						<Link to={matchedNav.configure}>Configure</Link>
					)}
				</header>
				<Layout.Content className="content">{children}</Layout.Content>
			</Layout>
		</Layout>
	);
}

function UserMenu({ user }: { user: RuntimeUser }) {
	const [open, setOpen] = useState(false);
	const trigger = useRef<HTMLButtonElement>(null);
	const ref = useDismissiblePopover<HTMLDivElement>(open, () => {
		setOpen(false);
		trigger.current?.focus();
	});
	const label = user.name || user.email || user.subject || 'Signed in';
	const initials = user.name
		? user.name
				.split(/\s+/)
				.slice(0, 2)
				.map(part => Array.from(part)[0])
				.join('')
				.toLocaleUpperCase()
		: Array.from(user.email || user.subject || '')
				.slice(0, 1)
				.join('')
				.toLocaleUpperCase();

	return (
		<div className="user-menu" ref={ref}>
			<Button
				ref={trigger}
				type="text"
				className="user-menu-trigger"
				aria-label={`Account: ${label}`}
				aria-expanded={open}
				aria-controls="user-menu-panel"
				onClick={() => setOpen(!open)}
			>
				<span className="user-avatar" aria-hidden="true">
					{initials || <UserRound size={16} />}
				</span>
				<span className="user-menu-name">{label}</span>
				<ChevronDown size={14} aria-hidden="true" />
			</Button>
			{open && (
				<section id="user-menu-panel" className="user-menu-panel" aria-label="Your account">
					<div className="user-menu-identity">
						<span className="user-menu-caption">Signed in as</span>
						<strong>{label}</strong>
						{user.email && user.email !== label && <span>{user.email}</span>}
					</div>
					{user.canLogout && (
						<form action={`${apiBase}/api/auth/logout`} method="post">
							<Button type="text" block htmlType="submit" icon={<LogOut size={16} />}>
								Sign out
							</Button>
						</form>
					)}
				</section>
			)}
		</div>
	);
}

function navigationGroups({ ui, config }: RuntimeInfo, dumpMode: boolean) {
	const { access, features } = ui;
	const grants = ui.governance?.permissions;
	const directory = { to: '/access/directory', label: 'Users & roles', icon: Building2 };
	const audit = access?.audit && { to: '/access/audit', label: 'Audit log', icon: ScrollText };
	if (access && !access.platformAdmin)
		return [{ title: 'Access', items: audit ? [directory, audit] : [directory] }];
	const local = !!config && !dumpMode && features?.configuration !== false;
	const writable = local && canConfigure(ui);
	const playground = features?.playground !== false;
	const logs = features?.logAccess;
	const groups: Array<{ title: string; items: NavItemConfig[] }> = [];
	const seenRoutes = new Set<string>();
	function group(title: string, ...items: (NavItemConfig | false | undefined)[]) {
		const visible = items.filter((item): item is NavItemConfig => {
			if (!item || seenRoutes.has(item.to)) return false;
			seenRoutes.add(item.to);
			return true;
		});
		if (visible.length) groups.push({ title, items: visible });
	}
	group(
		'',
		{ to: '/', label: 'Dashboard', icon: Home },
		!dumpMode && playground && { to: '/llm/playground', label: 'Playground', icon: Play },
		!dumpMode && canCompose(ui) && { to: '/composable-mcp', label: 'Composable MCP', icon: Cable },
		!dumpMode &&
			features?.telemetry !== false &&
			logs?.logs !== false && { to: '/llm/logs', label: 'Tracing', icon: ScrollText },
		!dumpMode &&
			features?.telemetry !== false &&
			(logs?.analytics ?? local) && { to: '/llm/analytics', label: 'Analytics', icon: BarChart3 },
		!dumpMode && showCosts(ui) && { to: '/llm/costs', label: 'Cost Management', icon: Coins },
		!dumpMode &&
			features?.costManagement !== false &&
			features?.dimensions && {
				to: '/llm/dimensions',
				label: 'Dimensions',
				icon: ListTree
			},
		!dumpMode && showKeys(ui) && { to: '/access/api-keys', label: 'Virtual Keys', icon: KeyRound },
		!dumpMode && features?.connectors && { to: '/connectors', label: 'Connectors', icon: Plug },
		ui.metering && { to: '/accounting', label: 'Usage & statements', icon: Coins },
		!!ui.fleet?.name && { to: '/fleet', label: 'Fleet · ' + ui.fleet.name, icon: Network }
	);
	group(
		'Inventory',
		...(dumpMode
			? [
					{ to: '/traffic/routes', label: 'Routes', icon: Route },
					{ to: '/llm/models', label: 'Models', icon: Bot },
					{ to: '/traffic/listeners', label: 'Listeners', icon: Network }
				]
			: collections.map(({ key, label, icon, configure }) => ({
					to: '/inventory/' + key,
					label,
					icon,
					heading: true,
					configure: writable ? configure : undefined
				}))),
		{ to: '/traffic/policies', label: 'Policies', icon: ShieldCheck },
		local && config?.binds && { to: '/traffic/listeners', label: 'Listeners', icon: Network },
		writable &&
			!config?.traffic && { to: '/traffic/get-started', label: 'Set up Traffic', icon: Route }
	);
	if (local) {
		group(
			'LLM',
			writable && !config?.llm && { to: '/llm/get-started', label: 'Set up LLM', icon: Bot },
			config?.llm && { to: '/llm/providers', label: 'Providers', icon: Boxes },
			config?.llm && { to: '/llm/policies', label: 'LLM Policies', icon: Bolt },
			config?.llm && { to: '/llm/guardrails', label: 'Guardrails', icon: Shield }
		);
		group(
			'MCP',
			writable && !config?.mcp && { to: '/mcp/get-started', label: 'Set up MCP', icon: Plug },
			config?.mcp && { to: '/mcp/servers', label: 'MCP Servers', icon: Server },
			config?.mcp && { to: '/mcp/policies', label: 'MCP Policies', icon: ShieldCheck },
			config?.mcp && { to: '/mcp/playground', label: 'MCP Playground', icon: Play }
		);
	}
	group(
		'Access',
		!!(access || ui.directorySubject || ui.mappingSubject || grants?.access) && directory,
		audit,
		local && { to: '/access/authentication', label: 'Authentication', icon: ShieldCheck },
		!dumpMode &&
			features?.costManagement !== false &&
			!showKeys(ui) &&
			!!grants?.roles && { to: '/access/api-keys', label: 'Role bindings', icon: KeyRound },
		playground && { to: '/access/client-setup', label: 'Client Setup', icon: Cable }
	);
	group(
		'Tools',
		(local || dumpMode) && { to: '/cel', label: 'CEL Playground', icon: Braces },
		local && { to: '/raw-config', label: 'Raw Configuration', icon: FileCode },
		!dumpMode && { to: '/settings', label: 'Settings', icon: SlidersHorizontal }
	);
	return groups;
}
