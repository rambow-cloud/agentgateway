import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Alert, Button, Form, Input, Modal, Select, Space, Table, Tag, Typography } from 'antd';
import { useState } from 'react';

import { ApiError } from '@/api/base';
import {
	type Change,
	changeMappings,
	getMappings,
	type Inventory,
	type Preview,
	type Resource
} from '@/api/mappingsApi';

const expiry = (until?: number | null) =>
	until ? new Date(until * 1000).toLocaleString() : 'No expiry';
const path = (r: Pick<Resource, 'namespace' | 'name'>) => r.namespace + '/' + r.name;

export function ResourceMappings({ actor }: { actor: string }) {
	const client = useQueryClient();
	const queryKey = ['directoryMappings', actor];
	const [selection, setSelection] = useState<string[]>([]);
	const [editing, setEditing] = useState<Resource[]>();
	const query = useQuery({
		queryKey,
		queryFn: () => getMappings(actor),
		retry: false,
		gcTime: 0,
		refetchInterval: editing ? 3000 : 15000
	});
	const data = query.isError ? undefined : query.data;
	// React Query keeps the same object for unchanged snapshots. Never
	// reuse a selection or a draft after visibility or ownership changes.
	const [previous, setPrevious] = useState(data);
	if (previous !== data) {
		setPrevious(data);
		setSelection([]);
		setEditing(undefined);
	}
	if (query.error)
		return (
			<Alert
				type="warning"
				message={query.error.message}
				action={<Button onClick={() => query.refetch()}>Retry</Button>}
			/>
		);
	if (!data) return <Table loading columns={[]} />;
	const rows = data.resources.filter(row => selection.includes(row.uid));
	return (
		<div className="page-stack">
			<Space wrap>
				<Typography.Text strong>Resource mappings</Typography.Text>
				<Tag>{data.cluster}</Tag>
				<Typography.Text type="secondary">
					HTTPRoute · Kubernetes · Usage attribution only
				</Typography.Text>
				<Button loading={query.isFetching} onClick={() => query.refetch()}>
					Reload
				</Button>
				{data.editable ? (
					<Button
						type="primary"
						disabled={rows.length === 0 || rows.length > 100 || !data.workspaces.length}
						onClick={() => setEditing(rows)}
					>
						Edit mappings{rows.length ? ' (' + rows.length + ')' : ''}
					</Button>
				) : (
					<Tag>Read only</Tag>
				)}
			</Space>
			{rows.length > 100 && <Alert type="warning" message="Select up to 100 resources." />}
			<Table
				rowKey="uid"
				dataSource={data.resources}
				scroll={{ x: true }}
				pagination={{ pageSize: 10, hideOnSinglePage: true }}
				rowSelection={
					data.editable
						? {
								selectedRowKeys: rows.map(row => row.uid),
								onChange: keys => setSelection(keys.map(String)),
								getCheckboxProps: row => ({
									disabled: row.conflict || (!row.available && !row.assignment)
								})
							}
						: undefined
				}
				locale={{ emptyText: 'No HTTPRoutes in scope.' }}
				columns={[
					{
						title: 'Resource',
						render: (_, r) => (
							<>
								<strong>{path(r)}</strong>
								<br />
								<Typography.Text type="secondary" copyable>
									{r.uid}
								</Typography.Text>
							</>
						)
					},
					{
						title: 'Organization / workspace',
						render: (_, r) =>
							r.assignment ? r.assignment.organization + ' / ' + r.assignment.workspace : '—'
					},
					{ title: 'Dimension', render: (_, r) => r.assignment?.dimension ?? '—' },
					{ title: 'User', render: (_, r) => r.assignment?.subject ?? '—' },
					{ title: 'Expires', render: (_, r) => (r.assignment ? expiry(r.assignment.until) : '—') },
					{ title: 'Version', render: (_, r) => (r.assignment ? 'v' + r.assignment.version : '—') },
					{
						title: 'Status',
						render: (_, r) =>
							r.conflict ? (
								<Tag color="warning">Conflict</Tag>
							) : r.assignment?.resolved ? (
								<Tag color="success">Resolved</Tag>
							) : !r.available || r.assignment ? (
								<Tag color="warning">Unresolved</Tag>
							) : (
								<Tag>Unassigned</Tag>
							)
					}
				]}
			/>
			{editing && data.editable && (
				<MappingEditor
					data={data}
					rows={editing}
					close={reset => {
						setEditing(undefined);
						if (reset) void client.resetQueries({ queryKey });
						else void query.refetch();
					}}
				/>
			)}
		</div>
	);
}

function MappingEditor({
	data,
	rows,
	close
}: {
	data: Inventory;
	rows: Resource[];
	close: (reset: boolean) => void;
}) {
	const [review, setReview] = useState<{ change: Change; preview: Preview }>();
	const [pending, setPending] = useState(false);
	const [error, setError] = useState<string>();
	const [form] = Form.useForm();
	const release = Form.useWatch('action', form) === 'release';
	const dimensions = rows[0].dimensions.filter(id =>
		rows.every(r => r.available && r.dimensions.includes(id))
	);
	const canRelease = rows.every(r => !!r.assignment);
	const noAction = !dimensions.length && !canRelease;
	const key = (w: Inventory['workspaces'][number]) => JSON.stringify([w.organization, w.id]);
	const submit = async (change: Change, confirmed?: Preview) => {
		setPending(true);
		setError(undefined);
		try {
			const preview = await changeMappings(change, confirmed);
			if (confirmed) close(true);
			else setReview({ change, preview });
		} catch (err) {
			if (err instanceof ApiError && [401, 403, 404, 412].includes(err.status)) {
				close(true);
				return;
			}
			setReview(undefined);
			setError(err instanceof Error ? err.message : 'Unable to update mappings.');
		} finally {
			setPending(false);
		}
	};
	const preview = review?.preview;
	return (
		<Modal
			open
			title={review ? 'Review resource mappings' : 'Edit resource mappings'}
			width={740}
			onCancel={() => close(false)}
			closable={!pending}
			maskClosable={false}
			keyboard={!pending}
			footer={
				<Space>
					<Button disabled={pending} onClick={() => close(false)}>
						Cancel
					</Button>
					{review && (
						<Button disabled={pending} onClick={() => setReview(undefined)}>
							Back
						</Button>
					)}
					<Button
						type="primary"
						disabled={!!preview?.conflict || noAction}
						loading={pending}
						onClick={() => (review ? submit(review.change, review.preview) : form.submit())}
					>
						{review ? 'Confirm changes' : 'Preview changes'}
					</Button>
				</Space>
			}
		>
			<div className="page-stack">
				{noAction && (
					<Alert
						type="warning"
						message="Select resources with a shared dimension or release existing mappings separately."
					/>
				)}
				{error && <Alert type="error" message={error} />}
				{preview && (
					<>
						<Alert
							type={preview.conflict ? 'warning' : 'info'}
							message={
								preview.conflict
									? 'Conflict. Release the existing assignment before moving a resource.'
									: preview.dimension
										? [
												'Assign to ' + preview.organization + ' / ' + preview.workspace,
												preview.dimension,
												preview.subject ?? 'No user',
												expiry(preview.until)
											].join(' · ')
										: 'Release mappings from ' + preview.organization + ' / ' + preview.workspace
							}
						/>
						<Table
							size="small"
							pagination={{ hideOnSinglePage: true }}
							rowKey={r => r.resource?.uid ?? r.uid ?? ''}
							dataSource={preview.changes}
							columns={[
								{
									title: 'HTTPRoute',
									render: (_, r) =>
										r.resource ? (
											<>
												{path(r.resource)}
												<br />
												<Typography.Text type="secondary">{r.resource.uid}</Typography.Text>
											</>
										) : (
											r.uid
										)
								},
								{
									title: 'Current assignment',
									render: (_, r) =>
										r.conflict
											? 'Conflict'
											: r.before
												? [r.before.dimension, r.before.subject, expiry(r.before.until)]
														.filter(Boolean)
														.join(' · ')
												: 'Unassigned'
								},
								{ title: 'Next version', render: (_, r) => (r.conflict ? '—' : 'v' + r.version) }
							]}
						/>
						<Typography.Text type="secondary">
							Applies to new usage only. Access, budget rules and historical charges stay unchanged.
						</Typography.Text>
					</>
				)}
				<Form
					hidden={!!review}
					form={form}
					layout="vertical"
					disabled={pending}
					initialValues={{ action: dimensions.length ? 'assign' : 'release' }}
					onFinish={({ workspace, dimension, subject, until, action }) => {
						const target = data.workspaces.find(w => key(w) === workspace);
						if (!target || noAction) return;
						const remove = action === 'release';
						void submit({
							actor: data.actor,
							cluster: data.cluster,
							organization: target.organization,
							workspace: target.id,
							uids: rows.map(r => r.uid),
							release: remove,
							dimension: remove ? null : dimension,
							subject: remove ? null : subject || null,
							until: !remove && until ? Math.floor(new Date(until).getTime() / 1000) : null
						});
					}}
				>
					<Typography.Paragraph>{rows.map(path).join(', ')}</Typography.Paragraph>
					<Form.Item name="action" label="Action">
						<Select
							options={[
								{ value: 'assign', label: 'Assign usage', disabled: !dimensions.length },
								{ value: 'release', label: 'Release mappings', disabled: !canRelease }
							]}
						/>
					</Form.Item>
					<Form.Item name="workspace" label="Organization / workspace" rules={[{ required: true }]}>
						<Select
							options={data.workspaces.map(w => ({
								value: key(w),
								label: w.organization + ' / ' + w.name + ' (' + w.id + ')'
							}))}
						/>
					</Form.Item>
					{!release && (
						<>
							<Form.Item name="dimension" label="Dimension" rules={[{ required: true }]}>
								<Select options={dimensions.map(value => ({ value }))} />
							</Form.Item>
							<Form.Item name="subject" label="User ID (optional)">
								<Input placeholder="Active organization member" />
							</Form.Item>
							<Form.Item name="until" label="Expires (local time, optional)">
								<Input type="datetime-local" />
							</Form.Item>
						</>
					)}
				</Form>
			</div>
		</Modal>
	);
}
