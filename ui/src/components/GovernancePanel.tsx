import { useMutation, useQuery } from '@tanstack/react-query';
import {
	Button,
	Form,
	Input,
	InputNumber,
	Select,
	Space,
	Table,
	type TableColumnsType,
	Tag
} from 'antd';
import { Plus, RefreshCw, Search, Trash2 } from 'lucide-react';
import { useEffect, useState } from 'react';

import { ApiError, requestJson } from '@/api/base';
import {
	type Binding,
	type Budget,
	type Kind,
	listResources,
	type Resource,
	type Session,
	type Spec,
	saveResource
} from '@/api/governance';
import { ConfirmDialog, Drawer, Panel, StatusBanner } from '@/components/Primitives';
import { useRuntimeInfo } from '@/hooks';

const labels = { policies: 'policy', roles: 'binding', budgets: 'budget', access: 'grant' };
const descriptions = {
	policies: 'Review route protection and check whether each policy has been applied.',
	roles: 'Virtual keys with the same user ID share a personal budget.',
	budgets: 'Monthly budgets apply across routes.',
	access: 'Management grants are read-only. Traffic roles are assigned separately.'
};

function details(row: Resource) {
	const s = row.spec;
	if ('roleBindingRef' in s)
		return (
			<>
				{s.roleBindingRef} · {s.role}
			</>
		);
	if ('roles' in s)
		return s.subjects
			.map(key => (key.user ? `${key.virtualKey} · ${key.user}` : key.virtualKey))
			.join(', ');
	if ('limit' in s)
		return (
			<>
				{s.limit.amount.toLocaleString()} {s.limit.unit} · {s.window.timeZone}
			</>
		);
	return s.subjects.map(subject => subject.name).join(', ');
}
function columns(kind: Kind): TableColumnsType<Resource> {
	const data: TableColumnsType<Resource> = [
		{
			sorter: (a, b) => a.name.localeCompare(b.name),
			title: {
				policies: 'Policy · HTTPRoute',
				roles: 'Binding',
				budgets: 'Budget',
				access: 'Grant'
			}[kind],
			render: (_, row) => <strong>{row.name}</strong>
		},
		{
			title: {
				policies: 'Binding · Role',
				roles: 'Virtual key · User',
				budgets: 'Monthly limit',
				access: 'Subjects'
			}[kind],
			render: (_, row) => details(row)
		}
	];
	if (kind === 'policies')
		data.push(
			{ title: 'Type', render: () => 'EnterpriseAgentgateway' },
			{
				title: 'Budget',
				render: (_, row) => ('budgetRef' in row.spec && row.spec.budgetRef) || '—'
			},
			{
				title: 'Status',
				render: (_, row) => {
					const c = row.status?.conditions?.[0];
					if (!c || c.observedGeneration !== row.generation) return <Tag>Pending</Tag>;
					return <Tag color={c.status === 'True' ? 'green' : 'orange'}>{c.reason}</Tag>;
				}
			}
		);
	if (kind === 'roles')
		data.push({
			title: 'Roles',
			render: (_, row) => 'roles' in row.spec && row.spec.roles.join(', ')
		});
	if (kind === 'budgets')
		data.push(
			{
				title: 'Scope',
				render: (_, row) => 'limit' in row.spec && (row.spec.scope ?? 'Namespace')
			},
			{ title: 'On exceed', render: (_, row) => 'limit' in row.spec && row.spec.onBudgetExceeded }
		);
	if (kind === 'access')
		data.push({
			title: 'Resources',
			render: (_, row) => 'grants' in row.spec && row.spec.grants.map(g => g.resource).join(', ')
		});
	return data;
}

export function GovernancePanel({ kind }: { kind: Kind }) {
	const ui = useRuntimeInfo().data?.ui;
	const session = ui?.governance;
	if (!session) return null;
	if (!session.permissions[kind])
		return (
			<StatusBanner state="info" title="Access unavailable">
				This feature is disabled or your account lacks permission.
			</StatusBanner>
		);
	const readOnly =
		(kind === 'budgets' || kind === 'roles') && ui.features?.costManagementWrites === false;
	return (
		<>
			{readOnly && (
				<StatusBanner state="info" title="Read-only mode">
					Cost management writes are disabled.
				</StatusBanner>
			)}
			<ResourcePanel
				key={JSON.stringify([session, readOnly])}
				kind={kind}
				session={session}
				readOnly={readOnly}
			/>
		</>
	);
}
function ResourcePanel({
	kind,
	session,
	readOnly
}: {
	kind: Kind;
	session: Session;
	readOnly: boolean;
}) {
	const { namespace, user } = session;
	const canCreate = !readOnly && session.permissions[kind]?.includes('create');
	const query = useQuery({
		queryKey: ['governance', namespace, user, kind],
		queryFn: () => listResources(kind),
		retry: false,
		refetchOnMount: 'always',
		gcTime: 0
	});
	const [search, setSearch] = useState('');
	const [editing, setEditing] = useState<Resource | null>();
	const items =
		query.data?.items.filter(row => row.name.includes(search.trim().toLowerCase())) ?? [];
	return (
		<div className="page-stack">
			<div className="key-toolbar">
				<span className="muted-copy">{descriptions[kind]}</span>
				<Space>
					<Button
						icon={<RefreshCw size={15} />}
						loading={query.isFetching}
						onClick={() => query.refetch()}
					>
						Refresh
					</Button>
					{canCreate && !query.isError && (
						<Button type="primary" icon={<Plus size={16} />} onClick={() => setEditing(null)}>
							Create {labels[kind]}
						</Button>
					)}
				</Space>
			</div>
			<Panel>
				<div className="key-toolbar">
					<Space>
						<strong>
							{
								{
									budgets: 'Budgets',
									policies: 'HTTPRoute policies',
									roles: 'Role bindings',
									access: 'Grants'
								}[kind]
							}
						</strong>
						<Tag>Namespace · {namespace}</Tag>
					</Space>
					<Input
						allowClear
						prefix={<Search size={16} />}
						placeholder="Search by name"
						aria-label="Search by name"
						value={search}
						onChange={e => setSearch(e.target.value)}
					/>
				</div>
				{query.error ? (
					<StatusBanner state="bad" title="Unable to load resources">
						{query.error.message}
					</StatusBanner>
				) : (
					<Table<Resource>
						rowKey="name"
						scroll={{ x: 760 }}
						loading={query.isPending}
						dataSource={items}
						pagination={{ hideOnSinglePage: true, pageSize: 15 }}
						columns={[
							...columns(kind),
							{ title: 'Source', render: (_, row) => <Tag>{row.managed ? 'External' : 'UI'}</Tag> },
							{
								align: 'right',
								render: (_, row) => (
									<Button onClick={() => setEditing(row)}>
										{row.managed ? 'View' : 'Details'}
									</Button>
								)
							}
						]}
					/>
				)}
			</Panel>
			{editing !== undefined && !query.isError && (
				<ResourceEditor
					kind={kind}
					readOnly={readOnly}
					session={session}
					row={editing}
					close={() => setEditing(undefined)}
					reload={() => query.refetch()}
				/>
			)}
		</div>
	);
}

const dns = {
	pattern: /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/,
	max: 63,
	message: 'Use up to 63 lowercase letters, digits or internal hyphens.'
};
const nameRules = [{ required: true }, dns];
const defaults: Budget = {
	scope: 'Namespace',
	limit: { unit: 'Tokens', amount: 100000 },
	reserve: 1000,
	window: { unit: 'Month', alignment: 'Calendar', timeZone: 'UTC' },
	onBudgetExceeded: 'Block'
};

function ResourceEditor({
	kind,
	row,
	readOnly,
	session,
	close,
	reload
}: {
	kind: Kind;
	row: Resource | null;
	readOnly: boolean;
	session: Session;
	close: () => void;
	reload: () => void;
}) {
	const [form] = Form.useForm();
	const [confirm, setConfirm] = useState(false);
	const rights = useQuery({
		queryKey: ['permissions', session.namespace, session.user, kind, row?.name],
		enabled: !readOnly && !!row && !row.managed,
		refetchInterval: 10000,
		queryFn: () =>
			requestJson<{ update: boolean; delete: boolean }>(
				`/api/${kind}/${encodeURIComponent(row?.name ?? '')}?permissions`
			),
		gcTime: 0,
		retry: false
	});
	const rightsKnown = !readOnly && !rights.isError && !row?.managed;
	const canDelete = rightsKnown && rights.data?.delete === true;
	useEffect(() => {
		if (!canDelete) setConfirm(false);
	}, [canDelete]);
	const writable =
		rightsKnown &&
		(row ? rights.data?.update === true : session.permissions[kind]?.includes('create') === true);
	const save = useMutation({
		mutationFn: ({ name, spec }: { name: string; spec?: Spec }) =>
			saveResource(kind, name, row?.resourceVersion, spec),
		onSuccess: () => {
			close();
			reload();
		}
	});
	const error = save.error;
	const conflict = error instanceof ApiError && error.status === 409;
	return (
		<Drawer
			title={row?.name ?? `Create ${labels[kind]}`}
			onClose={close}
			saving={save.isPending}
			error={
				conflict
					? 'The name is taken or the resource has changed. Close and refresh before retrying.'
					: (error?.message ?? rights.error?.message)
			}
			footer={
				<>
					{row && canDelete && (
						<Button danger disabled={save.isPending} onClick={() => setConfirm(true)}>
							Delete
						</Button>
					)}
					{writable && (
						<Button type="primary" loading={save.isPending} onClick={() => form.submit()}>
							Save
						</Button>
					)}
				</>
			}
		>
			{row && (
				<p className="muted-copy">
					Version {row.resourceVersion} · {row.managed ? 'Managed externally' : 'Managed in the UI'}
				</p>
			)}
			{row && 'grants' in row.spec ? (
				<div className="page-stack">
					<strong>{row.spec.subjects.map(s => `${s.kind} · ${s.name}`).join(', ')}</strong>
					{row.spec.grants.map(grant => (
						<div key={grant.resource}>
							<Tag>{grant.resource}</Tag>
							{grant.verbs.join(', ')}
						</div>
					))}
				</div>
			) : (
				<Form
					form={form}
					layout="vertical"
					disabled={!writable || save.isPending}
					initialValues={{
						name: row?.name,
						...(row?.spec ??
							(kind === 'budgets' ? defaults : kind === 'roles' ? { subjects: [{}] } : {}))
					}}
					onFinish={({ name, ...spec }) => {
						if (!writable) return;
						if (kind === 'budgets') spec.window = { ...defaults.window, ...spec.window };
						save.mutate({ name, spec: spec as Spec });
					}}
				>
					<Form.Item
						name="name"
						label={kind === 'policies' ? 'HTTPRoute name' : 'Name'}
						rules={nameRules}
					>
						<Input disabled={!!row || !writable} />
					</Form.Item>
					{kind === 'policies' ? (
						<>
							<Form.Item name="roleBindingRef" label="Role binding" rules={nameRules}>
								<Input />
							</Form.Item>
							<Form.Item name="role" label="Required role" rules={nameRules}>
								<Input />
							</Form.Item>
							<Form.Item
								name="budgetRef"
								label="Budget"
								rules={[dns]}
								normalize={value => value || undefined}
							>
								<Input placeholder="Optional" />
							</Form.Item>
						</>
					) : kind === 'budgets' ? (
						<BudgetFields />
					) : (
						<BindingFields writable={writable} />
					)}
				</Form>
			)}
			{confirm && row && canDelete && (
				<ConfirmDialog
					title={`Delete ${row.name}?`}
					destructive
					confirmLabel="Delete"
					onCancel={() => setConfirm(false)}
					onConfirm={() => {
						setConfirm(false);
						save.mutate({ name: row.name });
					}}
				>
					{kind === 'policies'
						? 'This removes protection from the route.'
						: 'Policies that reference this resource will deny traffic.'}
				</ConfirmDialog>
			)}
		</Drawer>
	);
}
function BudgetFields() {
	return (
		<>
			<Form.Item label="Scope" name="scope">
				<Select options={[{ value: 'Namespace' }, { value: 'User' }]} />
			</Form.Item>
			<Space wrap align="start">
				<Form.Item label="Monthly limit" name={['limit', 'amount']} rules={[{ required: true }]}>
					<InputNumber min={1} max={1e9} precision={0} />
				</Form.Item>
				<Form.Item label="Unit" name={['limit', 'unit']}>
					<Select options={[{ value: 'Tokens' }, { value: 'USD' }]} />
				</Form.Item>
				<Form.Item label="Reservation per request" name="reserve" rules={[{ required: true }]}>
					<InputNumber min={1} max={1e9} precision={0} />
				</Form.Item>
			</Space>
			<Form.Item label="Time zone" name={['window', 'timeZone']} rules={[{ required: true }]}>
				<Input />
			</Form.Item>
			<Form.Item label="When exceeded" name="onBudgetExceeded">
				<Select options={[{ value: 'Block' }, { value: 'Audit' }]} />
			</Form.Item>
		</>
	);
}
function BindingFields({ writable }: { writable: boolean }) {
	return (
		<>
			<Form.Item
				name="roles"
				label="Traffic roles"
				rules={[{ required: true, type: 'array', min: 1, max: 64, defaultField: dns }]}
			>
				<Select
					aria-label="Traffic roles"
					mode="tags"
					tokenSeparators={[',']}
					placeholder="Enter a role and press Enter"
				/>
			</Form.Item>
			<Form.List
				name="subjects"
				rules={[
					{
						validator: async (_, subjects: Binding['subjects']) => {
							for (const key of ['virtualKey', 'keyHash'] as const) {
								const values = subjects.map(s => s?.[key]).filter(Boolean);
								if (new Set(values).size !== values.length)
									throw new Error('Virtual key names and digests must be unique.');
							}
						}
					}
				]}
			>
				{(fields, { add, remove }, { errors }) => (
					<>
						{fields.map(({ name, key }) => (
							<div key={key}>
								<Space wrap align="start">
									<Form.Item name={[name, 'virtualKey']} label="Virtual key name" rules={nameRules}>
										<Input />
									</Form.Item>
									<Form.Item
										name={[name, 'user']}
										label="User ID"
										normalize={value => value || undefined}
										rules={[dns]}
									>
										<Input placeholder="Required for User budgets" />
									</Form.Item>
									{writable && fields.length > 1 && (
										<Button
											aria-label="Remove key"
											icon={<Trash2 size={15} />}
											onClick={() => remove(name)}
										/>
									)}
								</Space>
								<Form.Item
									name={[name, 'keyHash']}
									label="Key digest"
									rules={[
										{
											required: true,
											pattern: /^sha256:[0-9a-f]{64}$/,
											message: 'Enter sha256: followed by 64 lowercase hexadecimal digits.'
										}
									]}
								>
									<Input autoComplete="off" placeholder="SHA-256 digest only" />
								</Form.Item>
							</div>
						))}
						<Form.ErrorList errors={errors} />
						{writable && fields.length < 64 && (
							<Button icon={<Plus size={15} />} onClick={() => add()}>
								Add virtual key
							</Button>
						)}
					</>
				)}
			</Form.List>
		</>
	);
}
