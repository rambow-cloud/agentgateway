import { useQuery } from '@tanstack/react-query';
import { Link, useSearch } from '@tanstack/react-router';
import { Button, Table, Tag } from 'antd';
import { ChevronRight } from 'lucide-react';
import { useId } from 'react';

import { apiBase } from '@/api/base';
import { PageHeader, StatusBanner } from '@/components/Primitives';
import { useRuntimeInfo } from '@/hooks';
import '@/pages/Connectors.css';

type Grant = {
	status: string;
	last_used_at?: string;
	expiry?: {
		reauthorize_by?: string | null;
		grant?: { expires_at?: string; idle_deadline?: string };
		access_token?: { expires_at?: string };
		refresh_token?: { present?: boolean; expires_at?: string };
	};
};
type Target = {
	audience: string;
	connector: { displayName: string };
	target: { namespace: string; name: string; kind: string; section: string };
	grant: Grant;
};

function timestamp(value: unknown) {
	return typeof value === 'string' && Number.isFinite(Date.parse(value)) ? Date.parse(value) : null;
}

function date(value: unknown) {
	const t = timestamp(value);
	return t === null
		? 'Unknown'
		: new Date(t).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });
}

function lastUsed(value: string | undefined, now: number) {
	if (!value) return 'Never';
	const t = timestamp(value);
	if (t === null || t > now) return date(value);
	const minutes = Math.floor((now - t) / 60000);
	if (!minutes) return 'less than a minute ago';
	const relative = new Intl.RelativeTimeFormat('en');
	if (minutes < 60) return relative.format(-minutes, 'minute');
	if (minutes < 1440) return relative.format(-Math.floor(minutes / 60), 'hour');
	return date(value);
}

function limits(expiry: Grant['expiry']) {
	return [expiry?.grant?.expires_at, expiry?.grant?.idle_deadline]
		.map(timestamp)
		.filter(t => t !== null);
}

function reconnectBy(expiry: Grant['expiry']) {
	const limitsAt = limits(expiry);
	const until = timestamp(expiry?.reauthorize_by);
	if (until === null && !limitsAt.length) return 'Unknown';
	const deadline = until ?? Math.min(...limitsAt);
	const reasons = [
		[expiry?.grant?.idle_deadline, 'idle timeout'],
		[expiry?.grant?.expires_at, 'grant lifetime'],
		[expiry?.refresh_token?.expires_at, 'refresh token expiry'],
		[expiry?.access_token?.expires_at, 'access token expiry']
	].filter(([value]) => timestamp(value) === deadline);
	const formatted = date(new Date(deadline).toISOString());
	const reason = reasons.length === 1 ? reasons[0][1] : null;
	return until
		? formatted + (reason ? `, ${reason}` : '')
		: `Provider gave no expiry. No later than ${formatted}${reason ? ` (${reason})` : ''}`;
}

function GrantDetails({ expiry }: Pick<Grant, 'expiry'>) {
	const refresh = expiry?.refresh_token;
	return (
		<>
			<dt>Reconnect by</dt>
			<dd>{reconnectBy(expiry)}</dd>
			<dt>Grant lifetime</dt>
			<dd>
				Ends {date(expiry?.grant?.expires_at)}; ends if unused by{' '}
				{date(expiry?.grant?.idle_deadline)}
			</dd>
			<dt>Access token</dt>
			<dd>
				{expiry?.access_token?.expires_at
					? `Expires ${date(expiry.access_token.expires_at)}`
					: 'Expiry unknown'}
			</dd>
			<dt>Refresh token</dt>
			<dd>
				{refresh?.present === false
					? 'Not present'
					: refresh?.expires_at
						? `Expires ${date(refresh.expires_at)}`
						: refresh?.present === true
							? 'Present, expiry unknown'
							: 'Unknown'}
			</dd>
		</>
	);
}

function status(grant: Grant) {
	switch (grant.status) {
		case 'authorized': {
			const until = grant.expiry?.reauthorize_by;
			return until
				? `Authorized until ${new Date(until).toLocaleDateString(undefined, { dateStyle: 'medium' })}`
				: 'Authorized, expiry unknown';
		}
		case 'unauthorized':
			return 'Not authorized';
		case 'expired':
			return 'Expired';
		case 'failed':
			return 'Failed';
		case 'stale':
			return 'Needs re-authorization';
		case 'unreadable':
			return 'Unavailable: encryption key removed';
		default:
			return 'Status unavailable';
	}
}

// The service can reject its own audience without invalidating the UI session.
async function load(signal: AbortSignal) {
	async function read(path: string) {
		const res = await fetch(`${apiBase}/api/connectors/v1/${path}`, {
			signal,
			credentials: 'include',
			redirect: 'error',
			cache: 'no-store'
		});
		if (!res.ok) throw new Error('Cannot verify grants');
		const rows = await res.json();
		if (!Array.isArray(rows)) throw new Error('Invalid connector response');
		return rows;
	}
	const [targets, grants] = await Promise.all([read('targets'), read('grants')]);
	const fields = (values: unknown[]) =>
		values.every(value => typeof value === 'string' && value.length > 0);
	const byAudience = new Map<string, Grant>();
	const removed: string[] = [];
	for (const g of grants) {
		if (!fields([g?.status, g?.audience, g?.target?.section]) || byAudience.has(g.audience))
			throw new Error('Invalid grant');
		byAudience.set(g.audience, g);
		if (g.status === 'orphaned') removed.push(g.target.section);
	}
	const seen = new Set<string>();
	const rows: Target[] = [];
	for (const t of targets) {
		if (
			!fields([
				t?.audience,
				t?.connector?.displayName,
				t?.target?.namespace,
				t?.target?.name,
				t?.target?.kind,
				t?.target?.section,
				t?.grant?.status
			]) ||
			seen.has(t.audience)
		)
			throw new Error('Invalid target');
		seen.add(t.audience);
		const detail = byAudience.get(t.audience);
		const grant: Grant = { ...t.grant, ...detail };
		if (grant.status === 'orphaned') continue;
		if (grant.status === 'revoked') grant.status = 'unauthorized';
		// Two snapshots can straddle revocation. Only show verified authorizations.
		if (grant.status === 'authorized') {
			const until = grant.expiry?.reauthorize_by;
			if (
				!detail ||
				t.grant.status !== 'authorized' ||
				(until != null && timestamp(until) === null)
			)
				grant.status = 'unknown';
			else if ([...limits(grant.expiry), timestamp(until)].some(t => t !== null && t <= Date.now()))
				grant.status = 'expired';
		}
		rows.push({ ...t, grant });
	}
	rows.sort(
		(a, b) =>
			Number(a.grant.status === 'authorized') - Number(b.grant.status === 'authorized') ||
			a.connector.displayName.localeCompare(b.connector.displayName)
	);
	return { rows, removed };
}

export function ConnectorsPage() {
	const runtime = useRuntimeInfo();
	if (runtime.isPending) {
		return <StatusBanner state="info" title="Loading connector settings…" />;
	}
	return runtime.data?.ui.features?.connectors ? (
		<ConnectorList />
	) : (
		<StatusBanner state="info" title="Connectors are not enabled" />
	);
}

function useConnectors() {
	const instance = useId();
	return useQuery({
		queryKey: ['connectors', instance],
		queryFn: ({ signal }) => load(signal),
		retry: false,
		gcTime: 0,
		refetchOnWindowFocus: 'always',
		refetchInterval: 60000
	});
}

export function ConnectorHints({ audiences }: { audiences: Set<string> }) {
	const query = useConnectors();
	if (query.isError && audiences.size > 0) {
		return (
			<StatusBanner state="warn" title="Connector status unavailable">
				The route requested authorization, but connector status could not be checked right now.
			</StatusBanner>
		);
	}
	const rows = query.isSuccess
		? query.data.rows.filter(
				({ audience, target }) =>
					audiences.has(audience) &&
					audience ===
						`solo-connector://enterpriseagentgateway.solo.io/${target.kind}/${target.namespace}/${target.name}/${target.section}`
			)
		: [];
	if (!rows.length) return null;
	return (
		<StatusBanner state="info" title="The route requested authorization">
			Check Connectors as the user of the route token, then reconnect manually.
			{rows.map(row => (
				<div key={row.audience}>
					<Link
						to="/connectors"
						search={{ audience: row.audience }}
						target="_blank"
						rel="noopener noreferrer"
					>
						{row.connector.displayName} · {row.target.name}/{row.target.section}
					</Link>
				</div>
			))}
		</StatusBanner>
	);
}

function ConnectorList() {
	const query = useConnectors();
	const { audience = null } = useSearch({ strict: false }) as { audience?: string };
	const { data, dataUpdatedAt } = query;
	return (
		<div className="page-stack">
			<PageHeader
				title="Connectors"
				description="Sign in to the services your agents call for you. Tokens are never shown."
			/>
			{query.isError ? (
				<StatusBanner state="bad" title="Connector status unavailable">
					<Button onClick={() => void query.refetch()}>Retry</Button>
				</StatusBanner>
			) : !data ? (
				<StatusBanner state="loading" title="Checking connectors" />
			) : (
				<>
					{audience && !data.rows.some(t => t.audience === audience) && (
						<StatusBanner state="info" title="Connector not found" />
					)}
					<Table<Target>
						locale={{ emptyText: 'No connectors yet' }}
						rowKey="audience"
						dataSource={data.rows}
						className="connectors"
						pagination={false}
						scroll={{ x: 650 }}
						rowClassName={row => (row.audience === audience ? 'connector-selected' : '')}
						expandable={{
							expandIcon: ({ expanded, onExpand, record }) => (
								<Button
									type="text"
									size="small"
									aria-expanded={expanded}
									aria-label={`${expanded ? 'Collapse' : 'Expand'} ${record.connector.displayName}`}
									onClick={e => onExpand(record, e)}
								>
									<ChevronRight
										size={14}
										style={{ transform: expanded ? 'rotate(90deg)' : undefined }}
									/>
								</Button>
							),
							expandedRowRender: row => (
								<div className="connector-detail">
									{row.grant.status === 'unauthorized' && (
										<span>
											Your agents can't use {row.connector.displayName} until you connect.
										</span>
									)}

									{row.grant.status === 'authorized' && (
										<span>
											{row.grant.expiry?.reauthorize_by
												? `Connected until ${new Date(row.grant.expiry.reauthorize_by).toLocaleDateString(undefined, { month: 'short', day: 'numeric' })}.`
												: `Connected. ${row.connector.displayName} didn't say when it ends.`}
										</span>
									)}
									<dl>
										<dt>Backend</dt>
										<dd>
											{row.target.namespace}/{row.target.name} <code>{row.target.kind}</code>
										</dd>
										<dt>Target</dt>
										<dd>
											<code>{row.target.section}</code>
										</dd>
										<dt>Audience</dt>
										<dd>
											<code>{row.audience}</code>
										</dd>
										{row.grant.status === 'authorized' && (
											<GrantDetails expiry={row.grant.expiry} />
										)}
									</dl>
								</div>
							)
						}}
						columns={[
							{
								title: 'Connector',
								render: (_, row) => (
									<strong>
										<span className="connector-icon">{row.connector.displayName.slice(0, 1)}</span>
										{row.connector.displayName}
										<small className="connector-backend">
											{row.target.namespace}/{row.target.name}
										</small>
									</strong>
								)
							},
							{
								title: 'Last used',
								render: (_, row) => lastUsed(row.grant.last_used_at, dataUpdatedAt)
							},
							{
								title: 'Status',
								render: (_, row) => {
									const text = status(row.grant);
									return (
										<Tag color={text.startsWith('Authorized') ? 'success' : undefined}>{text}</Tag>
									);
								}
							},
							{
								render: (_, row) =>
									row.grant.status !== 'authorized' && (
										<Button className="connector-action" type="primary" shape="round" disabled>
											{row.grant.status === 'unauthorized' ? 'Connect' : 'Reconnect'}
										</Button>
									)
							}
						]}
					/>
					{data.removed.length > 0 && <div>Removed by an admin: {data.removed.join(', ')}.</div>}
					{data.rows.some(t => t.grant.status !== 'authorized') && (
						<div className="muted">
							Authorization is unavailable in this deployment. You can check existing grants.
						</div>
					)}
				</>
			)}
		</div>
	);
}
