import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Button, Form, Input, InputNumber, Modal, Select, Space, Table, Tag } from 'antd';
import { Plus, RefreshCw } from 'lucide-react';
import { useState } from 'react';

import {
	decideQuotaRequest,
	listQuotaState,
	type QuotaExtensionRecord,
	type QuotaRequestRecord,
	revokeQuotaExtension,
	submitQuotaRequest,
	withdrawQuotaRequest
} from '@/api/quotaApi';
import { Panel, StatusBanner } from '@/components/Primitives';
import { randomUuid } from '@/randomUuid';

const STATUS_COLORS: Record<QuotaRequestRecord['status'], string> = {
	pending: 'processing',
	approved: 'success',
	rejected: 'error',
	withdrawn: 'default',
	expired: 'warning'
};

function effectiveSum(base: string, delta: string, unit: 'USD' | 'Tokens'): string {
	if (unit === 'Tokens' && /^\d+$/.test(base) && /^\d+$/.test(delta)) {
		return `${(BigInt(base) + BigInt(delta)).toLocaleString()} Tokens`;
	}
	const b = Number(base);
	const d = Number(delta);
	if (!Number.isFinite(b) || !Number.isFinite(d)) return `${base} + ${delta}`;
	const sum = b + d;
	return unit === 'USD' ? `$${sum.toFixed(2)}` : `${Math.round(sum).toLocaleString()} Tokens`;
}

export function QuotaRequestsView() {
	const client = useQueryClient();
	const [form] = Form.useForm();
	const [submitOpen, setSubmitOpen] = useState(false);
	const [idempotencyKey, setIdempotencyKey] = useState(() => randomUuid());
	const [decisionTarget, setDecisionTarget] = useState<{
		req: QuotaRequestRecord;
		decision: 'approve' | 'reject';
	} | null>(null);
	const [decisionReason, setDecisionReason] = useState('');

	const query = useQuery({
		queryKey: ['costs', 'quota-requests'],
		queryFn: ({ signal }) => listQuotaState(signal),
		retry: false,
		gcTime: 0
	});

	const invalidate = () => client.invalidateQueries({ queryKey: ['costs', 'quota-requests'] });

	const submit = useMutation({
		mutationFn: submitQuotaRequest,
		onSuccess: () => {
			setSubmitOpen(false);
			form.resetFields();
			return invalidate();
		}
	});

	const withdraw = useMutation({
		mutationFn: withdrawQuotaRequest,
		onSuccess: invalidate
	});

	const decide = useMutation({
		mutationFn: (args: {
			id: string;
			decision: 'approve' | 'reject';
			reason: string;
			version: number;
		}) =>
			decideQuotaRequest(args.id, {
				decision: args.decision,
				reason: args.reason,
				version: args.version
			}),
		onSuccess: () => {
			setDecisionTarget(null);
			setDecisionReason('');
			return invalidate();
		}
	});

	const revoke = useMutation({
		mutationFn: (id: string) => revokeQuotaExtension(id, 'Revoked by approver'),
		onSuccess: invalidate
	});

	const mutationError = submit.error ?? withdraw.error ?? decide.error ?? revoke.error;

	return (
		<div className="page-stack">
			{mutationError && (
				<StatusBanner state="bad" title="Quota action failed">
					{mutationError instanceof Error ? mutationError.message : 'Request failed'}
				</StatusBanner>
			)}

			<Panel>
				<div className="key-toolbar">
					<strong>My quota requests</strong>
					<Space>
						<Button
							icon={<RefreshCw size={14} />}
							loading={query.isFetching}
							onClick={() => void invalidate()}
						>
							Refresh
						</Button>
						<Button
							type="primary"
							icon={<Plus size={14} />}
							onClick={() => {
								setIdempotencyKey(randomUuid());
								submit.reset();
								setSubmitOpen(true);
							}}
						>
							Request temporary quota
						</Button>
					</Space>
				</div>

				{query.isError ? (
					<StatusBanner state="warn" title="Quota requests unavailable">
						{query.error instanceof Error ? query.error.message : 'Unable to load quota requests.'}
					</StatusBanner>
				) : (
					<Table<QuotaRequestRecord>
						rowKey="id"
						size="small"
						style={{ marginTop: 12 }}
						loading={query.isPending}
						dataSource={query.data?.mine ?? []}
						pagination={{ pageSize: 8, hideOnSinglePage: true }}
						locale={{ emptyText: 'No personal quota requests yet.' }}
						columns={[
							{
								title: 'Budget / Entry',
								render: (_, r) => `${r.budgetName} / ${r.entryName}`
							},
							{
								title: 'Base + Delta',
								render: (_, r) =>
									`${r.baseLimit} + ${r.deltaAmount} ${r.unit} → ${effectiveSum(r.baseLimit, r.deltaAmount, r.unit)}`
							},
							{
								title: 'Duration',
								dataIndex: 'durationHours',
								render: (h: number) => `${h} h`
							},
							{
								title: 'Status',
								dataIndex: 'status',
								render: (s: QuotaRequestRecord['status']) => <Tag color={STATUS_COLORS[s]}>{s}</Tag>
							},
							{
								title: 'Reason',
								dataIndex: 'reason'
							},
							{
								title: 'Actions',
								render: (_, r) =>
									r.status === 'pending' ? (
										<Button
											size="small"
											danger
											loading={withdraw.isPending}
											onClick={() => withdraw.mutate(r.id)}
										>
											Withdraw
										</Button>
									) : (
										<span className="muted-copy">{r.decisionReason || '—'}</span>
									)
							}
						]}
					/>
				)}
			</Panel>

			{query.data?.canApprove && (
				<Panel>
					<strong>Approval inbox</strong>
					<Table<QuotaRequestRecord>
						rowKey="id"
						size="small"
						style={{ marginTop: 12 }}
						dataSource={query.data.inbox}
						pagination={{ pageSize: 8, hideOnSinglePage: true }}
						locale={{ emptyText: 'No delegated requests in your approval scope.' }}
						columns={[
							{ title: 'Applicant', dataIndex: 'applicant' },
							{
								title: 'Scope',
								render: (_, r) => [r.organization, r.workspace].filter(Boolean).join('/')
							},
							{
								title: 'Impact preview',
								render: (_, r) =>
									`${r.budgetName}/${r.entryName}: ${r.baseLimit} + ${r.deltaAmount} ${r.unit} → ${effectiveSum(r.baseLimit, r.deltaAmount, r.unit)} (${r.durationHours}h)`
							},
							{ title: 'Reason', dataIndex: 'reason' },
							{
								title: 'Status',
								dataIndex: 'status',
								render: (s: QuotaRequestRecord['status']) => <Tag color={STATUS_COLORS[s]}>{s}</Tag>
							},
							{
								title: 'Decision',
								render: (_, r) =>
									r.status === 'pending' ? (
										<Space>
											<Button
												size="small"
												type="primary"
												onClick={() => {
													decide.reset();
													setDecisionReason('');
													setDecisionTarget({ req: r, decision: 'approve' });
												}}
											>
												Approve
											</Button>
											<Button
												size="small"
												danger
												onClick={() => {
													decide.reset();
													setDecisionReason('');
													setDecisionTarget({ req: r, decision: 'reject' });
												}}
											>
												Reject
											</Button>
										</Space>
									) : (
										<span className="muted-copy">
											{r.approver ? `${r.approver} · ${r.decisionReason || r.status}` : '—'}
										</span>
									)
							}
						]}
					/>
				</Panel>
			)}

			<Panel>
				<strong>Temporary allowance extensions</strong>
				<Table<QuotaExtensionRecord>
					rowKey="id"
					size="small"
					style={{ marginTop: 12 }}
					dataSource={query.data?.extensions ?? []}
					pagination={{ pageSize: 8, hideOnSinglePage: true }}
					locale={{ emptyText: 'No temporary quota extensions.' }}
					columns={[
						{
							title: 'Target',
							render: (_, e) => `${e.budgetName} / ${e.entryName} (${e.subject})`
						},
						{
							title: 'Base + Temporary',
							render: (_, e) =>
								`${e.baseLimit} + ${e.deltaAmount} ${e.unit} → ${effectiveSum(e.baseLimit, e.deltaAmount, e.unit)}`
						},
						{
							title: 'Expires',
							dataIndex: 'expiresAt',
							render: (v: string) => new Date(v).toLocaleString()
						},
						{
							title: 'State',
							render: (_, e) => {
								if (e.revokedAt) return <Tag color="error">Revoked</Tag>;
								if (Date.parse(e.expiresAt) <= Date.now()) return <Tag>Expired</Tag>;
								return <Tag color="success">Active</Tag>;
							}
						},
						...(query.data?.canApprove
							? [
									{
										title: 'Action',
										render: (_: unknown, e: QuotaExtensionRecord) =>
											!e.revokedAt && Date.parse(e.expiresAt) > Date.now() ? (
												<Button
													size="small"
													danger
													loading={revoke.isPending}
													onClick={() => revoke.mutate(e.id)}
												>
													Revoke
												</Button>
											) : (
												'—'
											)
									}
								]
							: [])
					]}
				/>
			</Panel>

			<Modal
				open={submitOpen}
				title="Request temporary quota increase"
				okText="Submit request"
				confirmLoading={submit.isPending}
				cancelButtonProps={{ disabled: submit.isPending }}
				closable={!submit.isPending}
				maskClosable={!submit.isPending}
				onCancel={() => {
					if (!submit.isPending) setSubmitOpen(false);
				}}
				onOk={() => void form.submit()}
			>
				<Form
					form={form}
					layout="vertical"
					initialValues={{ unit: 'USD', durationHours: 24 }}
					onFinish={values => {
						submit.mutate({
							idempotencyKey,
							organization: String(values.organization ?? '').trim(),
							workspace: String(values.workspace ?? '').trim(),
							budgetName: String(values.budgetName ?? '').trim(),
							entryName: String(values.entryName ?? '').trim(),
							unit: values.unit,
							baseLimit: String(values.baseLimit ?? '0').trim(),
							deltaAmount: String(values.deltaAmount ?? '').trim(),
							durationHours: Number(values.durationHours),
							reason: String(values.reason ?? '').trim()
						});
					}}
				>
					<Form.Item name="organization" label="Organization" rules={[{ required: true }]}>
						<Input placeholder="e.g. acme" />
					</Form.Item>
					<Form.Item name="workspace" label="Workspace">
						<Input placeholder="Optional workspace" />
					</Form.Item>
					<Form.Item name="budgetName" label="Budget name" rules={[{ required: true }]}>
						<Input placeholder="e.g. team-monthly" />
					</Form.Item>
					<Form.Item name="entryName" label="Entry name" rules={[{ required: true }]}>
						<Input placeholder="e.g. usd-cap" />
					</Form.Item>
					<Space style={{ width: '100%' }}>
						<Form.Item name="unit" label="Unit" rules={[{ required: true }]}>
							<Select
								style={{ width: 110 }}
								options={[
									{ value: 'USD', label: 'USD' },
									{ value: 'Tokens', label: 'Tokens' }
								]}
							/>
						</Form.Item>
						<Form.Item name="baseLimit" label="Base limit" rules={[{ required: true }]}>
							<Input placeholder="100" />
						</Form.Item>
						<Form.Item name="deltaAmount" label="Additional delta" rules={[{ required: true }]}>
							<Input placeholder="20" />
						</Form.Item>
					</Space>
					<Form.Item name="durationHours" label="Duration (hours)" rules={[{ required: true }]}>
						<InputNumber min={1} max={720} style={{ width: '100%' }} />
					</Form.Item>
					<Form.Item name="reason" label="Reason" rules={[{ required: true }]}>
						<Input.TextArea
							rows={3}
							maxLength={1000}
							placeholder="Why is temporary headroom needed?"
						/>
					</Form.Item>
				</Form>
			</Modal>

			<Modal
				open={Boolean(decisionTarget)}
				title={
					decisionTarget?.decision === 'approve'
						? 'Approve quota increase'
						: 'Reject quota increase'
				}
				okText={decisionTarget?.decision === 'approve' ? 'Approve' : 'Reject'}
				okButtonProps={{
					danger: decisionTarget?.decision === 'reject',
					disabled: decisionTarget?.decision === 'reject' && !decisionReason.trim()
				}}
				confirmLoading={decide.isPending}
				cancelButtonProps={{ disabled: decide.isPending }}
				closable={!decide.isPending}
				maskClosable={!decide.isPending}
				onCancel={() => {
					if (!decide.isPending) setDecisionTarget(null);
				}}
				onOk={() => {
					if (!decisionTarget) return;
					decide.mutate({
						id: decisionTarget.req.id,
						decision: decisionTarget.decision,
						reason: decisionReason.trim(),
						version: decisionTarget.req.version
					});
				}}
			>
				{decisionTarget && (
					<div className="page-stack">
						<p>
							Applicant: <strong>{decisionTarget.req.applicant}</strong> · Target:{' '}
							<strong>
								{decisionTarget.req.budgetName}/{decisionTarget.req.entryName}
							</strong>
						</p>
						<p>
							Effective ceiling:{' '}
							<strong>
								{decisionTarget.req.baseLimit} + {decisionTarget.req.deltaAmount}{' '}
								{decisionTarget.req.unit} →{' '}
								{effectiveSum(
									decisionTarget.req.baseLimit,
									decisionTarget.req.deltaAmount,
									decisionTarget.req.unit
								)}
							</strong>{' '}
							for {decisionTarget.req.durationHours} hours.
						</p>
						<Input.TextArea
							rows={3}
							maxLength={1000}
							value={decisionReason}
							onChange={e => setDecisionReason(e.target.value)}
							placeholder={
								decisionTarget.decision === 'reject'
									? 'Rejection reason (required)'
									: 'Optional approval note'
							}
						/>
					</div>
				)}
			</Modal>
		</div>
	);
}
