import { useQuery } from '@tanstack/react-query';
import { Alert, Button, Form, Input, Popconfirm, Space, Table, Tag, Typography } from 'antd';
import { Download, RefreshCw } from 'lucide-react';
import { useState } from 'react';

import { apiBase, requestJson } from '@/api/base';
import { PageHeader, Panel } from '@/components/Primitives';
import { useRuntimeInfo } from '@/hooks';

interface AuditEvent {
	id: string;
	resourceId: string;
	requestId: string;
	summary: string;
	persistence: string;
	occurredMs: number;
	actor: string;
	actorName?: string;
	origin: string;
	action: string;
	resource: string;
	target: string;
	organization: string;
	workspace: string;
	generation: number | null;
	status: number;
}
interface Page {
	events: AuditEvent[];
	next: string | null;
}

export function AuditPage() {
	const runtime = useRuntimeInfo({ watchAccess: true });
	const access = runtime.data?.ui.access;
	if (runtime.isPending) return null;
	if (runtime.isError || !access?.audit)
		return <Alert type="error" message="Audit access required." />;
	return (
		<History
			key={JSON.stringify([access.subject, access.platformAdmin])}
			subject={access.subject}
			platformAdmin={access.platformAdmin}
			selfName={runtime.data?.user?.name || runtime.data?.user?.email}
			canExport={!!access.auditExport}
		/>
	);
}

function History({
	subject,
	platformAdmin,
	selfName,
	canExport
}: {
	subject: string | null;
	platformAdmin: boolean;
	selfName?: string | null;
	canExport: boolean;
}) {
	const [filters, setFilters] = useState('');
	const [pages, setPages] = useState<string[]>([]);
	const [invalid, setInvalid] = useState(false);
	const params = new URLSearchParams(filters);
	if (pages.length) params.set('before', pages[pages.length - 1]);
	const search = params.toString();
	const query = useQuery({
		queryKey: ['managementAudit', search, subject, platformAdmin],
		queryFn: () => requestJson<Page>(`/api/audit?${search}`),
		retry: false,
		gcTime: 0
	});
	const submit = (fields: Record<string, string>) => {
		const next = new URLSearchParams();
		for (const [key, value] of Object.entries(fields)) {
			if (!value?.trim()) continue;
			next.set(
				key,
				key === 'from' || key === 'to' ? String(new Date(value).getTime()) : value.trim()
			);
		}
		const from = next.has('from') ? Number(next.get('from')) : undefined;
		const to = next.has('to') ? Number(next.get('to')) : undefined;
		const bad =
			(from !== undefined && !Number.isFinite(from)) ||
			(to !== undefined && !Number.isFinite(to)) ||
			(from !== undefined && to !== undefined && from > to);
		setInvalid(bad);
		if (bad) return;
		setFilters(next.toString());
		setPages([]);
	};
	const cursor = query.data?.next;
	const first = query.data?.events[0];
	// Bound downloads by the visible page even if a newer event arrives first.
	const download = new URLSearchParams(filters);
	if (first) {
		download.set('before', `${first.occurredMs}:${first.id}~`);
		download.set('limit', String(query.data?.events.length));
	}
	return (
		<div className="page-stack">
			<PageHeader
				title="Audit log"
				description="Management changes and denied requests. Times are shown in your local time zone."
				actions={
					<Space wrap>
						<Button
							icon={<RefreshCw size={15} />}
							loading={query.isFetching}
							onClick={() => query.refetch()}
						>
							Refresh
						</Button>
						{canExport && first && !query.isError && (
							<Button
								href={`${apiBase}/api/audit/export?${download}`}
								icon={<Download size={15} />}
							>
								Export page
							</Button>
						)}
					</Space>
				}
			/>
			<Panel>
				<ArchiveStatus />
				<Form layout="vertical" onFinish={submit}>
					<Space wrap align="end">
						{['Actor', 'Resource', 'Organization', 'Workspace', 'From', 'To'].map(label => (
							<Form.Item key={label} name={label.toLowerCase()} label={label}>
								<Input
									allowClear
									placeholder={label === 'Actor' ? 'Exact subject ID' : undefined}
									type={label === 'From' || label === 'To' ? 'datetime-local' : 'text'}
								/>
							</Form.Item>
						))}
						<Form.Item>
							<Button type="primary" htmlType="submit">
								Search
							</Button>
						</Form.Item>
					</Space>
				</Form>
				{invalid && <Alert type="error" message="From must be earlier than or equal to To." />}
				{query.isError ? (
					<Alert type="error" message={query.error.message} />
				) : (
					<>
						<Table<AuditEvent>
							rowKey="id"
							scroll={{ x: true }}
							loading={query.isPending}
							dataSource={query.data?.events}
							pagination={false}
							expandable={{
								expandedRowRender: row => (
									<Space wrap>
										Correlation ID{' '}
										<Typography.Text copyable code>
											{row.requestId}
										</Typography.Text>
										Identity source · {row.origin}
										Subject{' '}
										<Typography.Text code copyable>
											{row.actor}
										</Typography.Text>
										{row.resourceId && (
											<>
												Resource ID{' '}
												<Typography.Text copyable code>
													{row.resourceId}
												</Typography.Text>
											</>
										)}
										{row.summary && <span>{row.summary}</span>}
										{row.persistence && <Tag>{row.persistence}</Tag>}
									</Space>
								)
							}}
							columns={[
								{ title: 'Time', render: (_, row) => new Date(row.occurredMs).toLocaleString() },
								{
									title: 'Actor',
									render: (_, row) => {
										const name =
											row.origin === 'idp'
												? row.actorName || (row.actor === subject && selfName)
												: row.origin === 'admin'
													? 'Local administrator'
													: 'Unknown actor';
										if (!name || name === row.actor) return row.actor;
										return (
											<div title={row.actorName ? 'Current directory name' : undefined}>
												<strong>{name}</strong>
												<br />
												<Typography.Text type="secondary" copyable>
													{row.actor}
												</Typography.Text>
											</div>
										);
									}
								},
								{
									title: 'Organization / workspace',
									render: (_, row) =>
										[row.organization, row.workspace].filter(Boolean).join(' / ') || '—'
								},
								{ title: 'Action', dataIndex: 'action' },
								{ title: 'Resource', dataIndex: 'resource' },
								{ title: 'Target', render: (_, row) => row.target || '—' },
								{ title: 'Version', render: (_, row) => row.generation ?? '—' },
								{
									title: 'Result',
									render: (_, row) =>
										row.persistence === 'reloadFailed' || row.persistence === 'reloadTimeout' ? (
											<Tag color="orange">
												{row.persistence === 'reloadFailed'
													? 'Saved · reload failed'
													: 'Saved · reload timed out'}
											</Tag>
										) : (
											<Tag color={!row.status ? 'gold' : row.status < 400 ? 'green' : 'red'}>
												{!row.status
													? 'Pending'
													: [401, 403].includes(row.status)
														? 'Denied'
														: row.status < 400
															? 'Succeeded'
															: `Failed (${row.status})`}
											</Tag>
										)
								}
							]}
						/>
						<Space>
							<Button disabled={!pages.length} onClick={() => setPages(pages.slice(0, -1))}>
								Newer
							</Button>
							<Button disabled={!cursor} onClick={() => cursor && setPages([...pages, cursor])}>
								Older
							</Button>
						</Space>
					</>
				)}
			</Panel>
		</div>
	);
}

type ArchiveState = {
	organization: string;
	held: boolean;
	revision: number;
	head: number;
	digest: string | null;
	candidate: string | null;
	retentionDays: number;
	expired: number;
	failures: number;
	pending: number;
};
function ArchiveStatus() {
	const ui = useRuntimeInfo({ watchAccess: true }).data?.ui;
	const actor = ui?.access;
	const [error, setError] = useState('');
	const [busy, setBusy] = useState(false);
	const path = '/api/audit/archive';
	const data = useQuery({
		queryKey: ['archiveStatus', actor],
		queryFn: () => requestJson<ArchiveState[]>(path),
		enabled: !!ui?.auditArchive && !!actor?.audit,
		refetchInterval: 15000,
		retry: false,
		gcTime: 0
	});
	if (!ui?.auditArchive || !actor?.audit) return null;
	async function change(
		{ organization, revision }: ArchiveState,
		action: string,
		candidate?: string | null
	) {
		if (busy || !actor?.subject) return;
		setError('');
		setBusy(true);
		try {
			await requestJson(path, {
				method: 'POST',
				headers: {
					'content-type': 'application/json',
					'x-agentgateway-expected-subject': encodeURIComponent(JSON.stringify(actor.subject))
				},
				body: JSON.stringify({ organization, action, revision, candidate })
			});
		} catch (e) {
			setError(e instanceof Error ? e.message : 'Operation failed');
		} finally {
			await data.refetch();
			setBusy(false);
		}
	}
	const writable = !ui.configReadOnly && !!actor.subject;
	return (
		<div style={{ marginBottom: 20 }}>
			<Typography.Title level={5}>Audit archive</Typography.Title>
			{(data.isError || error) && (
				<Alert type="error" message={error || 'Delivery status unavailable'} />
			)}
			<Table<ArchiveState>
				pagination={false}
				loading={data.isPending}
				dataSource={data.data}
				rowKey="organization"
				scroll={{ x: true }}
				columns={[
					{ title: 'Organization', render: (_, r) => r.organization || 'Unscoped' },
					{
						title: 'Delivery',
						render: (_, r) =>
							r.failures ? (
								<Tag color="red">Retrying · {r.failures} failures</Tag>
							) : r.pending ? (
								'Pending'
							) : r.head ? (
								'Delivered'
							) : (
								'Waiting for events'
							)
					},
					{
						title: 'Chain head',
						render: (_, r) =>
							r.digest ? (
								<Typography.Text copyable={{ text: r.digest }}>
									#{r.head} · {r.digest.slice(0, 10)}
								</Typography.Text>
							) : (
								'—'
							)
					},
					{
						title: 'Retention',
						render: (_, r) => (
							<Space>
								{r.retentionDays} days{r.held && <Tag color="gold">Legal hold</Tag>}
							</Space>
						)
					},
					{ title: 'Expired batches', dataIndex: 'expired' },
					{
						title: 'Local evidence',
						render: (_, r) => (
							<Space>
								{writable && actor.platformAdmin && (
									<Popconfirm
										key={r.revision}
										title={r.held ? 'Release legal hold?' : 'Freeze local deletion?'}
										onConfirm={() => change(r, r.held ? 'release' : 'hold')}
									>
										<Button disabled={busy}>{r.held ? 'Release hold' : 'Place hold'}</Button>
									</Popconfirm>
								)}
								{writable && actor.auditDelete && (
									<Popconfirm
										key={JSON.stringify([r.revision, r.candidate])}
										title={`Delete expired batch ${r.candidate?.slice(0, 12)}?`}
										description="The verified archive copy will be retained."
										onConfirm={() => change(r, 'purge', r.candidate)}
									>
										<Button danger disabled={r.held || !r.candidate || busy}>
											Delete expired batch
										</Button>
									</Popconfirm>
								)}
								{!(writable && (actor.auditDelete || actor.platformAdmin)) && 'Read only'}
							</Space>
						)
					}
				]}
			/>
		</div>
	);
}
