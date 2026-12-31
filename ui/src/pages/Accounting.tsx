import { useQuery } from '@tanstack/react-query';
import {
	Alert,
	Button,
	Form,
	Input,
	Modal,
	Select,
	Space,
	Table,
	Tabs,
	Tag,
	Typography
} from 'antd';
import { Download, RefreshCw } from 'lucide-react';
import { useState } from 'react';

import { getDirectory } from '@/api/accessApi';
import { apiBase, requestJson } from '@/api/base';
import { PageHeader, Panel } from '@/components/Primitives';
import { useRuntimeInfo } from '@/hooks';
import { randomUuid } from '@/randomUuid';

type Summary = {
	items: number;
	tokens: string;
	unknown: number;
	tools: number;
	supplier: string;
	allocation: string;
	subscription: string;
};
type Line = {
	id: string;
	attempt: number;
	gateway: string;
	workspace: string;
	user?: string;
	center: string;
	model: string;
	provider: string;
	kind: string;
	serviceMonth: string;
	priceVersion: string;
	tokens: number | null;
	cached: number | null;
	supplier: string | null;
	allocation: string | null;
	subscription: string | null;
	status: number | null;
	streaming: boolean;
	interrupted: boolean;
	reason: string;
};
type Budget = {
	workspace: string;
	user?: string;
	name: string;
	used: string;
	reserved: string;
	limit: string;
	overflow: string;
	unit: string;
	alerts: number[];
	unknown: number;
	mode: string;
	zone: string;
};
type Report = {
	organizations: string[];
	statement: {
		period: string;
		organization: string;
		closedBy: string | null;
		totals: Summary;
		groups: Record<string, Record<string, Summary>>;
		lines: Line[];
	};
	budgets: Budget[];
};
const month = () => new Date().toISOString().slice(0, 7);
const money = (s: string | null) =>
	s == null ? '—' : `$${s.replace(/(\.\d*?[1-9])0+$/, '$1').replace(/\.0+$/, '')}`;
const endpoint = '/api/accounting';

export function AccountingPage() {
	const runtime = useRuntimeInfo({ watchAccess: true });
	if (runtime.isPending) return null;
	const ui = runtime.data?.ui;
	if (!ui?.metering || !ui.access?.platformAdmin)
		return <Alert type="warning" message="Accounting requires metering and platform access." />;
	return (
		<Ledger
			key={JSON.stringify(ui.access)}
			actor={ui.access.subject}
			writable={!ui.configReadOnly && !!ui.access.subject}
		/>
	);
}

function Ledger({ actor, writable }: { actor: string | null; writable: boolean }) {
	const orgs = useQuery({
		queryKey: ['ledgerOrgs', actor],
		queryFn: getDirectory,
		retry: false,
		gcTime: 0
	});
	const [organization, setOrganization] = useState<string>();
	const org = organization ?? orgs.data?.organizations[0]?.id ?? '';
	const [period, setPeriod] = useState(month);
	const [dimension, setDimension] = useState('workspace');
	const [dialog, setDialog] = useState<{
		action: 'close' | 'adjust';
		id: string;
		org: string;
		period: string;
	}>();
	const [error, setError] = useState('');
	const [busy, setBusy] = useState(false);
	const params = new URLSearchParams({ organization: org, period }).toString();
	const result = useQuery({
		queryKey: ['statement', actor, params],
		queryFn: () => requestJson<Report>(`${endpoint}?${params}`),
		enabled: !!period && orgs.isSuccess,
		gcTime: 0,
		retry: false,
		refetchInterval: dialog ? false : 20000
	});
	const data = result.data;
	const statement = data?.statement;
	const summary = statement?.totals;
	const open = (action: 'close' | 'adjust') => {
		setError('');
		setDialog({ action, id: randomUuid(), org, period });
	};
	const save = async (values: Record<string, string>) => {
		if (!dialog || busy) return;
		setBusy(true);
		setError('');
		const target = new URLSearchParams({ period: dialog.period, organization: dialog.org });
		const body =
			dialog.action === 'adjust'
				? { action: 'adjust', id: dialog.id, ...values }
				: { action: 'close' };
		try {
			await requestJson(`${endpoint}?${target}`, {
				method: 'POST',
				headers: {
					'Content-Type': 'application/json',
					'X-Agentgateway-Expected-Subject': encodeURIComponent(JSON.stringify(actor))
				},
				body: JSON.stringify(body)
			});
			setDialog(undefined);
			await result.refetch();
		} catch (e) {
			setError(e instanceof Error ? e.message : String(e));
		} finally {
			setBusy(false);
		}
	};
	if (orgs.isError || result.isError)
		return (
			<Alert
				type="error"
				message={orgs.error?.message ?? result.error?.message}
				action={
					<Button
						onClick={() => {
							void orgs.refetch();
							void result.refetch();
						}}
					>
						Retry
					</Button>
				}
			/>
		);
	const totals = Object.entries(statement?.groups[dimension] ?? {}).map(([name, v]) => ({
		name,
		...v
	}));
	const required = [{ required: true, whitespace: true }];
	return (
		<div className="page-stack">
			<PageHeader
				title="Usage & statements"
				description="USD · UTC accounting months. Monthly budgets reset in their configured time zones."
				actions={
					<Space wrap>
						<Select
							style={{ minWidth: 180 }}
							aria-label="Organization"
							value={org}
							onChange={setOrganization}
							options={[
								...(orgs.data?.organizations ?? []).map(o => ({
									label: `${o.name} (${o.id})`,
									value: o.id
								})),
								...(result.data?.organizations ?? [])
									.filter(id => id && !orgs.data?.organizations.some(o => o.id === id))
									.map(id => ({ label: id, value: id })),
								{ value: '', label: 'Unassigned traffic' }
							]}
						/>
						<Input
							style={{ width: 160 }}
							type="month"
							aria-label="Accounting month"
							value={period}
							onChange={e => setPeriod(e.target.value || month())}
						/>
						<Button icon={<RefreshCw size={15} />} onClick={() => result.refetch()}>
							Refresh
						</Button>
						<Button icon={<Download size={15} />} href={`${apiBase}${endpoint}/export?${params}`}>
							Export CSV
						</Button>
					</Space>
				}
			/>
			{summary && statement && (
				<>
					<Space wrap>
						{statement.closedBy ? (
							<Tag color="green">Closed by {statement.closedBy}</Tag>
						) : (
							<Tag>Open period</Tag>
						)}
						{writable && !statement.closedBy && (
							<>
								<Button onClick={() => open('adjust')}>Add adjustment</Button>
								<Button disabled={period >= month()} onClick={() => open('close')}>
									Close month
								</Button>
							</>
						)}
					</Space>
					{!!summary.unknown && (
						<Alert
							type="warning"
							message={`${summary.unknown} items have missing usage or pricing. Totals include only known amounts.`}
						/>
					)}
					<Panel>
						<Space wrap size="large">
							{Object.entries({
								'Supplier cost': money(summary.supplier),
								'Internal allocation': money(summary.allocation),
								'Software subscription': money(summary.subscription),
								'LLM tokens': summary.tokens,
								'Tool calls': summary.tools
							}).map(([label, value]) => (
								<div key={label}>
									<Typography.Text type="secondary">{label}</Typography.Text>
									<Typography.Title level={4}>{value}</Typography.Title>
								</div>
							))}
						</Space>
					</Panel>
					<Tabs
						items={[
							{
								key: 'totals',
								label: 'Reconciliation',
								children: (
									<Panel>
										<Select
											aria-label="Group by"
											style={{ width: 160 }}
											value={dimension}
											onChange={setDimension}
											options={Object.entries({
												workspace: 'Workspace',
												user: 'User',
												model: 'Model / tool',
												costCenter: 'Cost center',
												gateway: 'Gateway'
											}).map(([value, label]) => ({ value, label }))}
										/>
										<Table
											rowKey="name"
											scroll={{ x: true }}
											dataSource={totals}
											columns={[
												{ title: 'Group', render: (_, r) => r.name || 'Unassigned' },
												{ title: 'Items', dataIndex: 'items' },
												{ title: 'Tokens', dataIndex: 'tokens' },
												{ title: 'MCP calls', dataIndex: 'tools' },
												{ title: 'Supplier', render: (_, r) => money(r.supplier) },
												{ title: 'Allocated', render: (_, r) => money(r.allocation) },
												{ title: 'Subscription', render: (_, r) => money(r.subscription) },
												{ title: 'Unknown', dataIndex: 'unknown' }
											]}
										/>
									</Panel>
								)
							},
							{
								key: 'items',
								label: 'Line items',
								children: (
									<Panel>
										<Table
											scroll={{ x: true }}
											rowKey={r => JSON.stringify([r.id, r.attempt])}
											dataSource={statement.lines}
											columns={[
												{
													title: 'Event / attempt',
													render: (_, r) => (
														<Typography.Text copyable={{ text: r.id }}>
															{r.id.slice(-10)} / {r.attempt + 1}
														</Typography.Text>
													)
												},
												{
													title: 'Kind',
													render: (_, r) => (
														<Space wrap>
															{r.kind}
															{r.serviceMonth !== period && <Tag>Late · {r.serviceMonth}</Tag>}
															{r.interrupted && <Tag color="orange">Interrupted</Tag>}
															{r.streaming && <Tag>Stream</Tag>}
														</Space>
													)
												},
												{ title: 'Workspace', dataIndex: 'workspace' },
												{ title: 'User', dataIndex: 'user' },
												{ title: 'Cost center', dataIndex: 'center' },
												{ title: 'Gateway', dataIndex: 'gateway' },
												{ title: 'Model / tool', render: (_, r) => r.model || r.reason },
												{ title: 'Status', dataIndex: 'status' },
												{
													title: 'Tokens',
													render: (_, r) => r.tokens ?? (r.kind === 'llm' ? 'Unknown' : '—')
												},
												{ title: 'Cached', dataIndex: 'cached' },
												{ title: 'Supplier', render: (_, r) => money(r.supplier) },
												{ title: 'Allocated', render: (_, r) => money(r.allocation) },
												{ title: 'Subscription', render: (_, r) => money(r.subscription) },
												{ title: 'Price version', dataIndex: 'priceVersion' }
											]}
										/>
									</Panel>
								)
							},
							{
								key: 'budgets',
								label: 'Budgets',
								children: (
									<Panel>
										<p>
											Shared reservations and alerts for this calendar month. Overflow shows actual
											usage above the internal cap.
										</p>
										<Table
											rowKey={b => JSON.stringify([b.workspace, b.user, b.name])}
											scroll={{ x: true }}
											dataSource={data.budgets}
											columns={[
												{ title: 'Budget', dataIndex: 'name' },
												{ title: 'Workspace', render: (_, b) => b.workspace || 'All workspaces' },
												{ title: 'User', render: (_, b) => b.user || 'All users' },
												{ title: 'Time zone', dataIndex: 'zone' },
												{ title: 'Mode', dataIndex: 'mode' },
												{
													title: 'Used / limit',
													render: (_, b) => `${b.used} / ${b.limit} ${b.unit}`
												},
												{ title: 'Reserved', dataIndex: 'reserved' },
												{ title: 'Overflow', dataIndex: 'overflow' },
												{ title: 'Unknown', dataIndex: 'unknown' },
												{
													title: 'Alerts',
													render: (_, b) =>
														b.alerts.map(a => (
															<Tag key={a} color={a >= 100 ? 'red' : 'orange'}>
																{a}%
															</Tag>
														))
												}
											]}
										/>
									</Panel>
								)
							}
						]}
					/>
				</>
			)}
			{dialog && (
				<Modal
					open
					title={dialog.action === 'adjust' ? 'Add adjustment' : 'Close month'}
					onCancel={() => setDialog(undefined)}
					footer={null}
				>
					<p>
						{dialog.org || 'Unassigned traffic'} · {dialog.period}
					</p>
					{error && <Alert type="error" message={error} />}
					<Form layout="vertical" onFinish={save}>
						{dialog.action === 'close' ? (
							<p>
								Lock this statement. Late charges will post to an open period. This action cannot be
								undone.
							</p>
						) : (
							<>
								<Form.Item label="Category" name="category" rules={required}>
									<Select
										options={['supplier', 'allocation', 'subscription'].map(value => ({
											value,
											label: value
										}))}
									/>
								</Form.Item>
								<Form.Item label="Workspace" name="workspace" rules={required}>
									<Input maxLength={256} />
								</Form.Item>
								<Form.Item label="Cost center" name="center" rules={required}>
									<Input maxLength={256} />
								</Form.Item>
								<Form.Item label="Signed USD amount" name="amount" rules={required}>
									<Input />
								</Form.Item>
								<Form.Item label="Reason" name="reason" rules={required}>
									<Input maxLength={256} />
								</Form.Item>
							</>
						)}
						<Button type="primary" loading={busy} htmlType="submit">
							{dialog.action === 'close' ? 'Confirm close' : 'Record adjustment'}
						</Button>
					</Form>
				</Modal>
			)}
		</div>
	);
}
