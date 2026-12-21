import { useQuery } from '@tanstack/react-query';
import { Alert, Button, Form, Input, Space, Table, Tag, Typography } from 'antd';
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
			canExport={!!access.auditExport}
		/>
	);
}

function History({ subject, canExport }: { subject: string | null; canExport: boolean }) {
	const [filters, setFilters] = useState('');
	const [pages, setPages] = useState<string[]>([]);
	const [invalid, setInvalid] = useState(false);
	const params = new URLSearchParams(filters);
	if (pages.length) params.set('before', pages[pages.length - 1]);
	const search = params.toString();
	const query = useQuery({
		queryKey: ['managementAudit', search, subject],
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
		const bad =
			next.has('from') && next.has('to') && Number(next.get('from')) > Number(next.get('to'));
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
				<Form layout="vertical" onFinish={submit}>
					<Space wrap align="end">
						{['Actor', 'Resource', 'Organization', 'Workspace', 'From', 'To'].map(label => (
							<Form.Item key={label} name={label.toLowerCase()} label={label}>
								<Input
									allowClear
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
								{ title: 'Actor', dataIndex: 'actor' },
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
