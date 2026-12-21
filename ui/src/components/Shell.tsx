import { useQuery } from '@tanstack/react-query';
import { Link, Navigate, Outlet, useNavigate, useRouterState } from '@tanstack/react-router';
import { Button, Dropdown, Layout, Menu, type MenuProps } from 'antd';
import {
	BarChart3,
	Bolt,
	Bot,
	Braces,
	Building2,
	Cable,
	ChevronDown,
	Coins,
	FileCode2,
	GitFork,
	Globe,
	Home,
	KeyRound,
	LogOut,
	Menu as MenuIcon,
	MessageSquarePlus,
	Moon,
	Network,
	Play,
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
import { getSession } from '@/api/kubernetes';
import type { RuntimeInfo, RuntimeUser } from '@/api/runtimeApi';
import logoDark from '@/assets/agw-dark.svg';
import logoLight from '@/assets/agw-light.svg';
import { kubernetesUI } from '@/basePath';
import { buildVersionLabel } from '@/buildVersion';
import { preloadEditors } from '@/components/lazyEditor';
import { StatusBanner, Tooltip, useDismissiblePopover } from '@/components/Primitives';
import { useConfigDumpMode, useRuntimeInfo } from '@/hooks';
import { AccessPage } from '@/pages/Access';
import { KubernetesResources } from '@/pages/KubernetesResources';
import { useTheme } from '@/theme';

type NavItemConfig = {
	to: string;
	label: string;
	icon: React.ComponentType<{ size?: number }>;
	placeholder?: boolean;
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

export const Shell = kubernetesUI ? Kubernetes : Standalone;

function Kubernetes() {
	const path = useRouterState({ select: r => r.location.pathname });
	const { data, error } = useQuery({
		queryKey: ['kubernetes-session'],
		queryFn: getSession,
		retry: false,
		refetchInterval: 30000,
		refetchOnWindowFocus: 'always'
	});
	if (error || !data)
		return (
			<StatusBanner
				state={error ? 'bad' : 'loading'}
				title={error ? 'Unable to verify access' : 'Checking access'}
			>
				{error?.message}
			</StatusBanner>
		);
	const pages = [
		{ group: '', kind: 'budgets', to: '/llm/costs', label: 'Cost Management', icon: Coins },
		{
			group: '',
			kind: 'roles',
			to: '/access/api-keys',
			label: 'Virtual Keys',
			icon: KeyRound
		},
		{
			group: 'Inventory',
			kind: 'policies',
			to: '/traffic/policies',
			label: 'Policies',
			icon: ShieldCheck
		},
		{
			group: 'Settings',
			kind: 'access',
			to: '/access/directory',
			label: 'Management access',
			icon: Building2
		}
	] as const;
	const visible = pages.filter(item => data.permissions[item.kind]);
	const navGroups = [...new Set(visible.map(item => item.group))].map(title => ({
		title,
		items: visible.filter(item => item.group === title)
	}));
	if (visible.length && (path === '/' || path === '/login'))
		return <Navigate replace to={visible[0].to} />;
	const page = visible.find(item => item.to === path);
	if (!visible.length)
		return (
			<StatusBanner state="warn" title="No management access">
				Contact the administrator of {data.namespace}.
			</StatusBanner>
		);
	return (
		<AppLayout
			navGroups={navGroups}
			user={{ subject: data.user, name: null, email: null, canLogout: false }}
		>
			{page ? (
				<KubernetesResources
					key={`${data.user}:${page.kind}`}
					kind={page.kind}
					title={page.label}
					session={data}
				/>
			) : (
				<StatusBanner state="warn" title="Page unavailable">
					Choose an available page in the navigation.
				</StatusBanner>
			)}
		</AppLayout>
	);
}

function Standalone() {
	const router = useRouterState();

	const runtime = useRuntimeInfo();
	const mode = useConfigDumpMode();
	const dumpMode = mode.data?.mode === 'dump';
	const sections = runtime.data?.config;

	useEffect(preloadEditors, []);
	const access = runtime.data?.ui.access;
	const restricted =
		access &&
		!access.platformAdmin &&
		!(access.audit && router.location.pathname === '/access/audit');
	const navGroups = navigationGroups({
		fleet: runtime.data?.ui.fleet?.name,
		metering: runtime.data?.ui.metering,
		access,
		hasLlm: !dumpMode && (sections?.llm ?? true),
		hasMcp: !dumpMode && (sections?.mcp ?? true),
		hasTraffic: dumpMode || (sections?.traffic ?? true),
		hasBinds: dumpMode || (sections?.binds ?? false),
		dumpMode
	});
	return (
		<AppLayout navGroups={navGroups} user={runtime.data?.user} build={runtime.data?.build}>
			{runtime.data?.configReload && !runtime.data.configReload.synchronized && (
				<StatusBanner state="warn" title="Configuration reload failed">
					The last configuration reload was rejected, so the gateway is still running the previous
					configuration. Fix the configuration and save it to retry.
				</StatusBanner>
			)}
			{(runtime.data?.ui.configReadOnly || runtime.data?.ui.configStoreMode === 'readOnly') && (
				<StatusBanner state="info" title="Read-only mode">
					The UI is configured as read-only. Editing is disabled.
				</StatusBanner>
			)}
			{runtime.isPending ? null : restricted ? <AccessPage /> : <Outlet />}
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
		key: group.title,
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
		<Layout className="app-shell">
			<aside className="sidebar">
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

function navigationGroups(options: {
	fleet?: string;
	metering?: boolean;
	access?: { platformAdmin: boolean; audit?: boolean };
	hasBinds: boolean;
	hasLlm: boolean;
	hasMcp: boolean;
	hasTraffic: boolean;
	dumpMode: boolean;
}): ReadonlyArray<{ title: string; items: readonly NavItemConfig[] }> {
	const directory = { to: '/access/directory', label: 'Users & roles', icon: Building2 };
	const accessItems = [
		directory,
		...(options.access?.audit
			? [{ to: '/access/audit', label: 'Audit log', icon: ScrollText }]
			: [])
	];
	if (options.access && !options.access.platformAdmin)
		return [{ title: 'Access', items: accessItems }];
	const groups: Array<{ title: string; items: readonly NavItemConfig[] }> = [
		{
			title: 'Gateway',
			items: [
				{ to: '/', label: 'Overview', icon: Home },
				...(options.metering
					? [{ to: '/accounting', label: 'Usage & statements', icon: Coins }]
					: []),
				...(options.fleet
					? [{ to: '/fleet', label: 'Fleet · ' + options.fleet, icon: Network }]
					: [])
			]
		}
	];
	if (!options.dumpMode) {
		groups.push({
			title: 'LLM',
			items: options.hasLlm
				? [
						{ to: '/llm/models', label: 'Models', icon: Bot },
						{ to: '/llm/policies', label: 'Policies', icon: Bolt },
						{ to: '/llm/guardrails', label: 'Guardrails', icon: Shield },
						{ to: '/llm/costs', label: 'Costs', icon: Coins },
						{ to: '/llm/analytics', label: 'Analytics', icon: BarChart3 },
						{ to: '/llm/logs', label: 'Logs', icon: ScrollText },
						{ to: '/llm/playground', label: 'LLM Playground', icon: Play }
					]
				: [
						{
							to: '/llm/get-started',
							label: 'Get started',
							icon: Bot,
							placeholder: true
						}
					]
		});
		groups.push({
			title: 'MCP',
			items: options.hasMcp
				? [
						{ to: '/mcp/servers', label: 'Servers', icon: Server },
						{ to: '/mcp/policies', label: 'Policies', icon: ShieldCheck },
						{ to: '/mcp/playground', label: 'MCP Playground', icon: Play }
					]
				: [
						{
							to: '/mcp/get-started',
							label: 'Get started',
							icon: Server,
							placeholder: true
						}
					]
		});
		groups.push({
			title: 'Access',
			items: [
				...(options.access ? accessItems : []),
				{ to: '/access/api-keys', label: 'API Keys', icon: KeyRound },
				{ to: '/access/authentication', label: 'Authentication', icon: ShieldCheck },
				{ to: '/access/client-setup', label: 'Client Setup', icon: Cable }
			]
		});
	} else {
		groups.push({
			title: 'LLM',
			items: [
				{ to: '/llm/models', label: 'Models', icon: Bot },
				{ to: '/access/client-setup', label: 'Client Setup', icon: Cable }
			]
		});
	}
	groups.push({
		title: 'Traffic',
		items: options.dumpMode
			? [
					{ to: '/traffic/listeners', label: 'Listeners', icon: Network },
					{ to: '/traffic/routes', label: 'Routes', icon: Route },
					{ to: '/traffic/policies', label: 'Policies', icon: ShieldCheck }
				]
			: options.hasTraffic
				? [
						{ to: '/traffic/gateways', label: 'Gateways', icon: Network },
						...(options.hasBinds
							? [
									{
										to: '/traffic/listeners',
										label: 'Listeners',
										icon: Network
									}
								]
							: []),
						{ to: '/traffic/routes', label: 'Routes', icon: Route }
					]
				: [
						{
							to: '/traffic/get-started',
							label: 'Get started',
							icon: Network,
							placeholder: true
						}
					]
	});
	groups.push({
		title: 'Tools',
		items: options.dumpMode
			? [{ to: '/cel', label: 'CEL Playground', icon: Braces }]
			: [
					{ to: '/cel', label: 'CEL Playground', icon: Braces },
					{
						to: '/raw-config',
						label: 'Raw Configuration',
						icon: FileCode2,
						exact: true
					},
					{
						to: '/settings',
						label: 'Settings',
						icon: SlidersHorizontal
					}
				]
	});
	return groups;
}

function navItemActive(item: { to: string; exact?: boolean }, path: string) {
	if (item.to === '/') return path === '/';
	if (item.exact) return path === item.to;
	return path === item.to || path.startsWith(`${item.to}/`);
}
