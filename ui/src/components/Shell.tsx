import { Link, Outlet, useNavigate, useRouterState } from '@tanstack/react-router';
import { Button, Dropdown, Layout, Menu, type MenuProps } from 'antd';
import {
	Bot,
	Braces,
	Building2,
	Cable,
	ChevronDown,
	Coins,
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
import { buildVersionLabel } from '@/buildVersion';
import { preloadEditors } from '@/components/lazyEditor';
import { StatusBanner, Tooltip, useDismissiblePopover } from '@/components/Primitives';
import { useConfigDumpMode, useRuntimeInfo } from '@/hooks';
import { AccessPage } from '@/pages/Access';
import { collections } from '@/pages/Inventory';
import { useTheme } from '@/theme';

type NavItemConfig = {
	to: string;
	label: string;
	icon: React.ComponentType<{ size?: number }>;
	placeholder?: boolean;
	heading?: boolean;
	configure?: string;
	exact?: boolean;
};

const projectLinks = [
	{
		label: 'GitHub',
		href: 'https://github.com/agentgateway/agentgateway',
		icon: GitFork
	},
	{
		label: 'Documentation',
		href: 'https://agentgateway.dev/docs/standalone/latest/',
		icon: Globe
	},
	{
		label: 'Feedback',
		href: 'https://github.com/agentgateway/agentgateway/issues/new?title=UI%20feedback%3A%20&body=Thanks%20for%20trying%20the%20agentgateway%20UI.%0A%0AWhat%20happened%3F%0A%0AWhat%20did%20you%20expect%20instead%3F%0A%0AAny%20screenshots%2C%20logs%2C%20or%20config%20that%20would%20help%3F',
		icon: MessageSquarePlus
	}
] as const;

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
	const mode = useConfigDumpMode();
	const dumpMode = mode.data?.mode === 'dump';
	useEffect(preloadEditors, []);
	const access = runtime.data?.ui.access;
	const restricted =
		access &&
		!access.platformAdmin &&
		!(access.audit && router.location.pathname === '/access/audit');
	const navGroups = navigationGroups(runtime.data?.ui, dumpMode);
	return (
		<AppLayout navGroups={navGroups} user={runtime.data?.user} build={runtime.data?.build}>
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
				<AccessPage />
			) : (
				<Outlet
					key={JSON.stringify([
						runtime.data.user?.subject,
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
	navGroups,
	user,
	build,
	children
}: {
	navGroups: ReadonlyArray<{ title: string; items: readonly NavItemConfig[] }>;
	user?: RuntimeUser | null;
	build?: RuntimeInfo['build'];
	children: React.ReactNode;
}) {
	const router = useRouterState();
	const navigate = useNavigate();
	const { theme, toggleTheme } = useTheme();
	const [collapsed, setCollapsed] = useState(false);
	const nav = navGroups.flatMap(group => group.items);
	const matchedNav = nav
		.filter(item => navItemActive(item, router.location.pathname))
		.sort((left, right) => right.to.length - left.to.length)[0];
	const currentNav = matchedNav ?? nav[0];
	const CurrentIcon = currentNav.icon;
	const selectedKeys =
		(matchedNav || router.location.pathname === '/') && !currentNav.placeholder
			? [currentNav.to]
			: [];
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
				<Link to="/" className="brand" aria-label="agentgateway home">
					<img className="brand-logo brand-logo-light" src={logoLight} alt="agentgateway" />
					<img className="brand-logo brand-logo-dark" src={logoDark} alt="agentgateway" />
					{build?.version && (
						<small title={build.gitRevision}>{buildVersionLabel(build.version)}</small>
					)}
				</Link>
				<nav className="nav-list" aria-label="Primary">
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
							<span>{currentNav.label}</span>
						</Button>
					</Dropdown>
				</div>
				{user && <UserMenu user={user} />}
				<div className="sidebar-links">
					{projectLinks.map(link => {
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
					{matchedNav?.heading ? (
						<h1>{matchedNav.label}</h1>
					) : (
						matchedNav && <span>{matchedNav.label}</span>
					)}
					{matchedNav?.configure && <Link to={matchedNav.configure}>Configure</Link>}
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

function navigationGroups(
	ui: RuntimeInfo['ui'] | undefined,
	dumpMode: boolean
): ReadonlyArray<{ title: string; items: readonly NavItemConfig[] }> {
	const access = ui?.access;
	const directory = { to: '/access/directory', label: 'Users & roles', icon: Building2 };
	const accessItems = [
		directory,
		...(access?.audit ? [{ to: '/access/audit', label: 'Audit log', icon: ScrollText }] : [])
	];
	if (access && !access.platformAdmin) return [{ title: 'Access', items: accessItems }];
	const features = ui?.features;
	const grants = ui?.governance?.permissions;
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
		!dumpMode && { to: '/llm/playground', label: 'Playground', icon: Play },
		!dumpMode && canCompose(ui) && { to: '/composable-mcp', label: 'Composable MCP', icon: Cable },
		!dumpMode &&
			features?.logAccess?.logs === false &&
			features.logAccess.analytics && {
				to: '/llm/analytics',
				label: 'Analytics',
				icon: ScrollText
			},
		!dumpMode &&
			features?.logAccess?.logs !== false && {
				to: '/llm/logs',
				label: 'Tracing',
				icon: ScrollText
			},
		!dumpMode && features?.connectors && { to: '/connectors', label: 'Connectors', icon: Plug },
		!dumpMode &&
			features?.costManagement !== false &&
			(!grants || !!grants.budgets || !!grants['llm.budget']) && {
				to: '/llm/costs',
				label: 'Cost Management',
				icon: Coins
			},
		!dumpMode &&
			features?.dimensions && {
				to: '/llm/dimensions',
				label: 'Dimensions',
				icon: ListTree
			},
		!dumpMode &&
			features?.costManagement !== false &&
			(!features?.keyAccess || features.keyAccess.viewGlobal || features.keyAccess.viewLlm) &&
			(!grants || !!grants.virtualKeys || !!grants.roles) && {
				to: '/access/api-keys',
				label: 'Virtual Keys',
				icon: KeyRound
			},
		ui?.metering && { to: '/accounting', label: 'Usage & statements', icon: Coins },
		!!ui?.fleet?.name && { to: '/fleet', label: `Fleet · ${ui?.fleet?.name}`, icon: Network }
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
					to: `/inventory/${key}`,
					label,
					icon,
					heading: true,
					configure:
						ui && !ui.configReadOnly && ui.configStoreMode !== 'readOnly' ? configure : undefined
				}))),
		{ to: '/traffic/policies', label: 'Policies', icon: ShieldCheck }
	);
	group(
		'Access',
		...(access || ui?.directorySubject || ui?.mappingSubject || grants?.access ? [directory] : []),
		{ to: '/access/client-setup', label: 'Client Setup', icon: Cable },
		dumpMode
			? { to: '/cel', label: 'CEL Playground', icon: Braces }
			: { to: '/settings', label: 'Settings', icon: SlidersHorizontal }
	);
	return groups;
}

function navItemActive(item: { to: string; exact?: boolean }, path: string) {
	if (item.to === '/') return path === '/';
	if (item.exact) return path === item.to;
	return path === item.to || path.startsWith(`${item.to}/`);
}
