import { useQuery } from '@tanstack/react-query';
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
	expiry?: { reauthorize_by?: string };
};
type Target = {
	audience: string;
	connector: { displayName: string };
	target: { namespace: string; name: string; kind: string; section: string };
	grant: Grant;
};

function status(grant: Grant) {
	switch (grant.status) {
		case 'authorized': {
			const until = grant.expiry?.reauthorize_by;
			if (!until) return 'Authorized, expiry unknown';
			const time = Date.parse(until);
			if (!Number.isFinite(time)) return 'Status unavailable';
			return time > Date.now() ? `Authorized until ${new Date(time).toLocaleString()}` : 'Expired';
		}
		case 'unauthorized':
			return 'Not authorized';
		case 'expired':
			return 'Expired';
		case 'failed':
			return 'Failed';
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
	if (
		!targets.every(
			t =>
				fields([
					t?.audience,
					t?.connector?.displayName,
					t?.target?.namespace,
					t?.target?.name,
					t?.target?.kind,
					t?.target?.section,
					t?.grant?.status
				]) &&
				(t.grant.last_used_at == null || typeof t.grant.last_used_at === 'string') &&
				(t.grant.expiry?.reauthorize_by == null ||
					typeof t.grant.expiry.reauthorize_by === 'string')
		) ||
		!grants.every(g => fields([g?.status, g?.target?.section])) ||
		new Set(targets.map(t => t.audience)).size !== targets.length
	)
		throw new Error('Invalid connector response');
	const rows: Target[] = targets.filter(t => t.grant.status !== 'orphaned');
	rows.sort(
		(a, b) =>
			Number(a.grant.status === 'authorized') - Number(b.grant.status === 'authorized') ||
			a.connector.displayName.localeCompare(b.connector.displayName)
	);
	const removed = grants.filter(g => g.status === 'orphaned').map(g => g.target.section);
	return { rows, removed };
}

export function ConnectorsPage() {
	const ui = useRuntimeInfo().data?.ui;
	return ui?.features?.connectors ? (
		<ConnectorList />
	) : (
		<StatusBanner state="info" title="Connectors are not enabled" />
	);
}

function ConnectorList() {
	const instance = useId();
	const query = useQuery({
		queryKey: ['connectors', instance],
		queryFn: ({ signal }) => load(signal),
		retry: false,
		gcTime: 0,
		refetchOnWindowFocus: 'always',
		refetchInterval: 60000
	});
	const audience = new URLSearchParams(window.location.search).get('audience');
	const data = query.data;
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
									</strong>
								)
							},
							{
								title: 'Last used',
								render: (_, row) =>
									row.grant.last_used_at
										? new Date(row.grant.last_used_at).toLocaleString()
										: 'Never'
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
