import { useQuery, useQueryClient } from '@tanstack/react-query';
import {
	Alert,
	Button,
	Form,
	Input,
	InputNumber,
	Modal,
	Select,
	Space,
	Table,
	Tabs,
	Tag,
	Typography
} from 'antd';
import { Plus, RefreshCw } from 'lucide-react';
import { useEffect, useState } from 'react';

import {
	type AccessRequest,
	type ArchivedScope,
	type Binding,
	type Change,
	changeDirectory,
	type Directory,
	type Group,
	getDirectory,
	getKeyActivity,
	type Organization,
	type Place,
	type Role,
	type Scope,
	type User,
	type Workspace
} from '@/api/accessApi';
import { ApiError } from '@/api/base';
import { GovernancePanel } from '@/components/GovernancePanel';
import { PageHeader, Panel } from '@/components/Primitives';
import { ResourceMappings } from '@/components/ResourceMappings';
import { useStickyQueryParam } from '@/drawerRouteState';
import { invalidateConfigViews, useRuntimeInfo } from '@/hooks';

const isArchive = (change: Change) =>
	change.action === 'removeOrganization' || change.action === 'removeWorkspace';
const lifecycle = { suspendUser: 'Suspend', resumeUser: 'Resume', offboardUser: 'Offboard' };
type Editor =
	| { kind: 'proposal'; place?: Place }
	| { kind: 'decision'; request: AccessRequest; accept: boolean }
	| { kind: 'group'; organization: string; value?: Group }
	| { kind: 'onboard' }
	| { kind: 'lifecycle'; action: keyof typeof lifecycle; id: string }
	| { kind: 'user'; value?: User }
	| { kind: 'organization'; value?: Organization }
	| { kind: 'workspace'; organization: string; value?: Workspace }
	| { kind: 'membership'; place: Place; value?: Binding }
	| { kind: 'key'; scope: Scope }
	| { kind: 'confirm'; title?: string; label: string; change: Change };

const roles: Record<Role, string> = {
	workspaceAdmin: 'Workspace admin',
	developer: 'Developer',
	viewer: 'Viewer'
};
const required = [{ required: true, whitespace: true }];
const samePlace = (a: Place, b: Place) =>
	a.organization === b.organization && a.workspace === b.workspace;
const placeId = (place: Place) => JSON.stringify([place.organization, place.workspace]);
const scopeId = (scope: Scope) => JSON.stringify([scope.organization, scope.workspace, scope.user]);
const scopeName = (s: Scope) => [s.organization, s.workspace, s.user].join(' / ');
const models = (values: string[]) =>
	values.length ? (
		values.map(v => <Tag key={v}>{v}</Tag>)
	) : (
		<Typography.Text type="secondary">None</Typography.Text>
	);
const option = (u: User) => ({
	label: u.name === u.id ? u.id : `${u.name} (${u.id})`,
	value: u.id
});

const managedGroup = (data: Directory, g?: Group) =>
	data.provisioned?.some(
		r => r.subject === null && r.organization === g?.organization && r.id === g?.id
	);
function groupTree(groups: Group[]) {
	type Row = Group & { children?: Row[] };
	const key = (org: string, id: string) => JSON.stringify([org, id]);
	const rows = new Map<string, Row>(groups.map(g => [key(g.organization, g.id), { ...g }]));
	const roots: Row[] = [];
	for (const g of rows.values()) {
		const parent = g.parent && rows.get(key(g.organization, g.parent));
		if (parent) {
			parent.children ??= [];
			parent.children.push(g);
		} else roots.push(g);
	}
	return roots;
}

export function AccessPage() {
	const ui = useRuntimeInfo().data?.ui;
	const expected =
		ui?.access ?? (ui?.directorySubject ? { subject: ui.directorySubject } : undefined);
	return (
		<div className="page-stack">
			{expected ? (
				<DirectoryPage
					key={JSON.stringify(expected)}
					expected={expected}
					readOnly={!!ui?.configReadOnly}
					mappingSubject={ui?.mappingSubject}
				/>
			) : (
				<PageHeader title="Organizations & access" />
			)}
			{!expected && !ui?.governance && (
				<Alert type="info" message="Enable config.rbac with hybrid storage to manage access." />
			)}
			{!expected && ui?.mappingSubject && (
				<Panel>
					<ResourceMappings actor={ui.mappingSubject} />
				</Panel>
			)}
			{((!expected && !ui?.mappingSubject) || ui?.governance?.permissions.access) && (
				<GovernancePanel kind="access" />
			)}
		</div>
	);
}

function DirectoryPage({
	mappingSubject,
	expected,
	readOnly
}: {
	mappingSubject?: string;
	expected: { subject: string | null; platformAdmin?: boolean };
	readOnly: boolean;
}) {
	const client = useQueryClient();
	const [editor, setEditor] = useState<{ form: Editor; generation: number }>();
	const [secret, setSecret] = useState<{
		value: string;
		generation: number;
		scope: string;
		name: string;
	}>();
	const [saving, setSaving] = useState(false);
	const [error, setError] = useState<string>();
	const [filter, setFilter] = useState<string>();
	const [activity, setActivity] = useState<string>();
	const [search, setSearch] = useState('');
	const [requestedTab, setTab] = useStickyQueryParam('tab');
	const query = useQuery({
		queryKey: ['accessDirectory', expected],
		queryFn: async () => {
			const directory = await getDirectory();
			if (
				directory.principal.subject !== expected.subject ||
				(expected.platformAdmin !== undefined &&
					directory.principal.platformAdmin !== expected.platformAdmin)
			) {
				void client.invalidateQueries({ queryKey: ['runtime'] });
				throw new Error('The signed-in account changed. Refreshing access…');
			}
			return directory;
		},
		retry: false,
		refetchInterval: editor ? false : 10000,
		refetchOnWindowFocus: editor ? false : 'always',
		gcTime: 0
	});
	const data = query.data;
	const showSecret =
		secret &&
		!query.isError &&
		!readOnly &&
		data?.generation === secret.generation &&
		data.permissions.issueKeys.some(s => scopeId(s) === secret.scope) &&
		data.keys.some(k => k.name === secret.name && scopeId(k.scope) === secret.scope);
	useEffect(() => {
		if (secret && !showSecret) {
			setSecret(undefined);
			setError(
				'The directory changed or access could not be verified. Check the key before issuing another.'
			);
		}
	}, [showSecret, secret]);
	if (query.error)
		return (
			<Alert
				type="error"
				message={query.error.message}
				action={<Button onClick={() => query.refetch()}>Retry</Button>}
			/>
		);
	if (!data) return <Table loading columns={[]} />;
	const access = data.principal;
	const activeKey = data.keys.find(k => k.id === activity && k.activity);
	const p = data.permissions;
	const managedOrgs = new Set(p.manageWorkspaces);
	const tab =
		requestedTab &&
		(['organizations', 'workspaces', 'users', 'groups', 'requests', 'memberships', 'keys'].includes(
			requestedTab
		) ||
			(requestedTab === 'mappings' && mappingSubject) ||
			(requestedTab === 'archive' && data.archived?.length) ||
			(requestedTab === 'sync' && p.manageOrganizations && !readOnly && data.sync?.length) ||
			(requestedTab === 'reviews' && (p.manageOrganizations || managedOrgs.size)))
			? requestedTab
			: 'organizations';
	const managedPlaces = new Set(p.manageMembers.map(placeId));
	const reviews = new Map(data.reviews?.map(r => [scopeId(r.binding.scope), r]));
	const exitTasks = {
		idp: 'IdP account and sessions',
		kubernetes: 'Kubernetes RBAC',
		policies: 'Traffic policies and credentials'
	} as const;
	const editable = new Set(p.editBindings.map(scopeId));
	const inherited = new Set(data.inherited?.map(scopeId));
	const direct = new Map((data.directBindings ?? data.bindings).map(b => [scopeId(b.scope), b]));
	const issuable = new Set(p.issueKeys.map(scopeId));
	const counts = new Map<string, number>();
	for (const w of data.workspaces)
		counts.set(w.organization, (counts.get(w.organization) ?? 0) + 1);
	const writable = !readOnly;
	const platform = p.manageOrganizations && writable;
	const selected = data.organizations.some(o => o.id === filter) ? filter : undefined;
	const matches = (id: string) => !selected || selected === id;
	const open = (form: Editor) => {
		setError(undefined);
		setEditor({ form, generation: data.generation });
	};
	const remove = (label: string, change: Change) => (
		<Button type="link" danger onClick={() => open({ kind: 'confirm', label, change })}>
			{isArchive(change) ? 'Archive' : change.action === 'revokeKey' ? 'Revoke' : 'Remove'}
		</Button>
	);
	const confirm = (title: string, label: string, change: Change) => (
		<Button
			danger={change.action === 'reviewAccess' && !change.keep}
			onClick={() => open({ kind: 'confirm', title, label, change })}
		>
			{title}
		</Button>
	);
	const edit = (form: Editor) => (
		<Button type="link" onClick={() => open(form)}>
			Edit
		</Button>
	);
	async function save(change: Change) {
		if (!editor || saving) return;
		setSaving(true);
		setError(undefined);
		try {
			const saved = await changeDirectory(change, editor.generation, access.subject);
			setEditor(undefined);
			if (saved.key && change.action === 'issueKey') {
				const fresh = await query.refetch();
				if (fresh.isSuccess)
					setSecret({
						value: saved.key,
						generation: saved.generation,
						scope: scopeId(change.scope),
						name: change.name
					});
				else
					setError('Could not verify access after issuance. Check the key before issuing another.');
			}
			await invalidateConfigViews(client);
		} catch (e) {
			setError(e instanceof Error ? e.message : String(e));
			if (e instanceof ApiError && [403, 409, 412].includes(e.status)) {
				setEditor(undefined);
				await invalidateConfigViews(client);
			}
		} finally {
			setSaving(false);
		}
	}

	return (
		<div className="page-stack">
			<PageHeader
				title="Organizations & access"
				description="Assign management roles and model access separately. Each personal key belongs to one workspace membership."
				actions={
					<Space wrap>
						<Tag>{access.platformAdmin ? 'Platform admin' : access.subject}</Tag>
						<Button
							icon={<RefreshCw size={15} />}
							loading={query.isFetching}
							onClick={() => query.refetch()}
						>
							Refresh
						</Button>
					</Space>
				}
			/>
			{error && !editor && (
				<Alert type="error" message={error} closable onClose={() => setError(undefined)} />
			)}
			<Panel>
				<Space wrap>
					{tab === 'users' && (
						<Input
							allowClear
							placeholder="Search name or subject"
							aria-label="Search users"
							value={search}
							onChange={e => setSearch(e.target.value)}
						/>
					)}
					{tab !== 'users' && tab !== 'mappings' && (
						<Select
							aria-label="Filter organizations"
							style={{ minWidth: 220 }}
							placeholder="All organizations"
							allowClear
							options={data.organizations.map(option)}
							value={selected}
							onChange={setFilter}
						/>
					)}
					<Typography.Text type="secondary">Revision {data.generation}</Typography.Text>
				</Space>
				<Tabs
					activeKey={tab}
					onChange={setTab}
					tabBarExtraContent={
						platform &&
						(tab === 'users' ? (
							<Space>
								<Button
									disabled={!data.workspaces.length}
									onClick={() => open({ kind: 'onboard' })}
								>
									Onboard people
								</Button>
								<Button
									type="primary"
									icon={<Plus size={16} />}
									onClick={() => open({ kind: 'user' })}
								>
									Add user
								</Button>
							</Space>
						) : tab === 'organizations' ? (
							<Button
								type="primary"
								icon={<Plus size={16} />}
								onClick={() => open({ kind: 'organization' })}
							>
								Add organization
							</Button>
						) : null)
					}
					items={[
						{
							key: 'organizations',
							label: 'Organizations',
							children: (
								<Table
									rowKey="id"
									scroll={{ x: true }}
									dataSource={data.organizations.filter(o => matches(o.id))}
									locale={{
										emptyText: platform
											? 'Add users and an organization to get started.'
											: 'No organizations assigned.'
									}}
									columns={[
										{
											title: 'Organization',
											render: (_, o) => (
												<>
													<strong>{o.name}</strong> · {o.id} {o.provisioner && <Tag>SCIM</Tag>}
												</>
											)
										},
										{ title: 'Model limits', dataIndex: 'allowedModels', render: models },
										{
											title: 'Administrators',
											render: (_, o) =>
												managedOrgs.has(o.id) ? o.admins.join(', ') || 'None' : '—'
										},
										{
											title: 'Workspaces',
											render: (_, o) => counts.get(o.id) ?? 0
										},
										{
											render: (_, o) =>
												writable && (
													<Space wrap>
														{managedOrgs.has(o.id) && (
															<Button
																onClick={() => open({ kind: 'workspace', organization: o.id })}
															>
																Add workspace
															</Button>
														)}
														{managedOrgs.has(o.id) && (
															<Button onClick={() => open({ kind: 'group', organization: o.id })}>
																Add group
															</Button>
														)}
														{platform && edit({ kind: 'organization', value: o })}
														{platform && remove(o.id, { action: 'removeOrganization', id: o.id })}
													</Space>
												)
										}
									]}
								/>
							)
						},
						{
							key: 'workspaces',
							label: 'Workspaces',
							children: (
								<Table
									rowKey={w => JSON.stringify([w.organization, w.id])}
									scroll={{ x: true }}
									dataSource={data.workspaces.filter(w => matches(w.organization))}
									locale={{
										emptyText:
											'No workspaces. Organization administrators can add one from Organizations.'
									}}
									columns={[
										{ title: 'Organization', dataIndex: 'organization' },
										{
											title: 'Workspace',
											render: (_, w) => (
												<>
													<strong>{w.name}</strong> · {w.id}
												</>
											)
										},
										{ title: 'Model limits', dataIndex: 'allowedModels', render: models },
										{
											render: (_, w) => {
												const place = { organization: w.organization, workspace: w.id };
												const manage = managedOrgs.has(w.organization);
												return (
													writable && (
														<Space wrap>
															{managedPlaces.has(placeId(place)) && (
																<Button onClick={() => open({ kind: 'membership', place })}>
																	Add member
																</Button>
															)}
															{manage && (
																<Button onClick={() => open({ kind: 'proposal', place })}>
																	Invite
																</Button>
															)}
															{manage &&
																edit({ kind: 'workspace', organization: w.organization, value: w })}
															{manage &&
																remove(`${w.organization} / ${w.id}`, {
																	action: 'removeWorkspace',
																	organization: w.organization,
																	id: w.id
																})}
														</Space>
													)
												);
											}
										}
									]}
								/>
							)
						},
						...(mappingSubject
							? [
									{
										key: 'mappings',
										label: 'Resource mappings',
										children:
											tab === 'mappings' ? <ResourceMappings actor={mappingSubject} /> : null
									}
								]
							: []),
						...(data.archived?.length
							? [
									{
										key: 'archive',
										label: 'Archived',
										children: (
											<Table<ArchivedScope>
												rowKey={r => JSON.stringify([r.organization, r.workspace])}
												scroll={{ x: true }}
												dataSource={data.archived.filter(r => matches(r.organization))}
												columns={[
													{ title: 'Name', dataIndex: 'name' },
													{ title: 'Organization ID', dataIndex: 'organization' },
													{ title: 'Workspace ID', render: (_, r) => r.workspace ?? '—' },
													{
														title: 'Archived',
														render: (_, r) => new Date(r.archivedAt * 1000).toLocaleString()
													}
												]}
											/>
										)
									}
								]
							: []),
						...(platform && data.sync?.length
							? [
									{
										key: 'sync',
										label: 'IdP sync',
										children: data.sync
											.filter(b => matches(b.organization))
											.map(b => {
												const applied = b.last?.batch === b.batch;
												const conflicts = b.changes.some(c => c.reason);
												const ready = !b.stale && b.received === b.total;
												const source = data.organizations.find(
													o => o.id === b.organization
												)?.provisioner;
												const removals = b.changes.filter(c => c.action === 'Deactivate').length;
												return (
													<section key={b.organization}>
														<Space wrap>
															<Typography.Title level={5}>
																{b.organization} · Batch {b.batch}
															</Typography.Title>
															<Tag>SCIM · {source}</Tag>
															<Tag>{b.full ? 'Full scan' : 'Incremental'}</Tag>
															<Tag
																color={applied ? 'green' : b.stale || conflicts ? 'orange' : 'blue'}
															>
																{applied
																	? 'Applied'
																	: b.stale
																		? 'Outdated'
																		: !ready
																			? `${b.received} / ${b.total} received`
																			: conflicts
																				? 'Needs attention'
																				: 'Ready for review'}
															</Tag>
														</Space>
														<Typography.Paragraph type="secondary">
															{b.last
																? `Last applied · Batch ${b.last.batch} · ${b.last.changed} changes · ${new Date(b.last.completedAt * 1000).toLocaleString()}`
																: 'No batches applied yet.'}
														</Typography.Paragraph>
														{!applied &&
															(!ready ? (
																<Alert
																	type="info"
																	message={
																		b.stale
																			? 'The directory changed. Start a new scan.'
																			: `Waiting for the source to resume at offset ${b.received}. No changes applied.`
																	}
																/>
															) : (
																<>
																	<Space wrap>
																		<Typography.Text>
																			Source fields are read only. Local roles are managed under
																			Memberships.
																		</Typography.Text>
																		{conflicts ? (
																			<Button
																				loading={query.isFetching}
																				onClick={() => query.refetch()}
																			>
																				Retry preview
																			</Button>
																		) : (
																			confirm(
																				'Apply batch',
																				`${b.organization} · ${b.batch} · ${b.changes.length} changes · ${removals} deactivations`,
																				{
																					action: 'applySync',
																					organization: b.organization,
																					batch: b.batch
																				}
																			)
																		)}
																	</Space>
																	<Table
																		rowKey="userName"
																		dataSource={b.changes}
																		locale={{ emptyText: 'No changes' }}
																		columns={[
																			{ title: 'Identity subject', dataIndex: 'userName' },
																			{ title: 'Source name', dataIndex: 'displayName' },
																			{
																				title: 'Change',
																				render: (_, c) => (
																					<Tag
																						color={
																							c.reason
																								? 'red'
																								: c.action === 'Deactivate'
																									? 'orange'
																									: 'blue'
																						}
																					>
																						{c.action}
																					</Tag>
																				)
																			},
																			{ title: 'Conflict', render: (_, c) => c.reason ?? '—' }
																		]}
																	/>
																</>
															))}
													</section>
												);
											})
									}
								]
							: []),
						{
							key: 'users',
							label: 'Users',
							children: (
								<Table
									rowKey="id"
									scroll={{ x: true }}
									dataSource={data.users.filter(u =>
										[u.id, u.name].some(v => v.toLowerCase().includes(search.trim().toLowerCase()))
									)}
									columns={[
										{
											title: 'Name',
											render: (_, u) => (
												<>
													{u.name}{' '}
													{data.provisioned
														?.filter(r => r.subject === u.id)
														.map(r => (
															<Tag key={r.id}>
																SCIM · {r.organization} ·{' '}
																{data.organizations
																	.find(o => o.id === r.organization)
																	?.members.includes(u.id)
																	? 'Active'
																	: 'Inactive'}
															</Tag>
														))}
												</>
											)
										},
										{ title: 'Identity subject', dataIndex: 'id' },
										{
											title: 'Status',
											render: (_, u) => (
												<Tag color={u.suspended ? 'orange' : 'green'}>
													{u.suspended ? 'Suspended' : 'Active'}
												</Tag>
											)
										},
										{
											title: 'Workspaces',
											render: (_, u) => data.bindings.filter(b => b.scope.user === u.id).length
										},
										{
											render: (_, u) =>
												platform && (
													<Space>
														{edit({ kind: 'user', value: u })}
														{!u.protectedAdmin && u.id !== access.subject && (
															<>
																<Button
																	disabled={data.exits?.some(exit => exit.user === u.id)}
																	type="link"
																	onClick={() =>
																		open({
																			kind: 'lifecycle',
																			action: u.suspended ? 'resumeUser' : 'suspendUser',
																			id: u.id
																		})
																	}
																>
																	{u.suspended ? 'Resume' : 'Suspend'}
																</Button>
																<Button
																	type="link"
																	danger
																	onClick={() =>
																		open({ kind: 'lifecycle', action: 'offboardUser', id: u.id })
																	}
																>
																	Offboard
																</Button>
																{!u.suspended && remove(u.id, { action: 'removeUser', id: u.id })}
															</>
														)}
													</Space>
												)
										}
									]}
								/>
							)
						},
						{
							key: 'groups',
							label: 'Departments & groups',
							children: (
								<Table
									rowKey={g => JSON.stringify([g.organization, g.id])}
									scroll={{ x: true }}
									dataSource={groupTree((data.groups ?? []).filter(g => matches(g.organization)))}
									locale={{
										emptyText: managedOrgs.size
											? 'Add a department or a group from Organizations.'
											: 'Only organization administrators can view groups.'
									}}
									columns={[
										{
											title: 'Department / group',
											render: (_, g) => (
												<>
													<strong>{g.name}</strong> · {g.id} <Tag>{g.kind}</Tag>{' '}
													{managedGroup(data, g) && <Tag>SCIM · read-only members</Tag>}
												</>
											)
										},
										{ title: 'Organization', dataIndex: 'organization' },
										{ title: 'Direct members', render: (_, g) => g.members.join(', ') || 'None' },
										{
											title: 'Workspace grants',
											render: (_, g) =>
												g.grants.map(a => (
													<div key={a.workspace}>
														{a.workspace} · {roles[a.role]} {models(a.allowedModels)}
													</div>
												))
										},
										{
											render: (_, g) =>
												writable && (
													<Space>
														{edit({ kind: 'group', organization: g.organization, value: g })}
														{!managedGroup(data, g) &&
															remove(g.name, {
																action: 'removeGroup',
																organization: g.organization,
																id: g.id
															})}
													</Space>
												)
										}
									]}
								/>
							)
						},
						...(p.manageOrganizations || managedOrgs.size
							? [
									{
										key: 'reviews',
										label: 'Access reviews',
										children: (
											<div className="page-stack">
												<Typography.Text>
													Review each workspace grant every 90 days. Revoking a grant deletes its
													database keys and blocks current inheritance.
												</Typography.Text>
												<Table
													rowKey={b => scopeId(b.scope)}
													dataSource={data.bindings.filter(
														b =>
															matches(b.scope.organization) && managedOrgs.has(b.scope.organization)
													)}
													columns={[
														{
															title: 'Organization / workspace / user',
															render: (_, b) => scopeName(b.scope)
														},
														{ title: 'Role', render: (_, b) => roles[b.role] },
														{ title: 'Models', dataIndex: 'allowedModels', render: models },
														{
															title: 'Last review',
															render: (_, b) => {
																const review = reviews.get(scopeId(b.scope));
																return (
																	<>
																		{(!review ||
																			Date.now() / 1000 - review.reviewedAt >= 90 * 86400) && (
																			<Tag color="orange">Due</Tag>
																		)}
																		{review && (
																			<span>
																				{new Date(review.reviewedAt * 1000).toLocaleDateString()} ·{' '}
																				{review.reviewer ?? 'Local admin'}
																			</span>
																		)}
																	</>
																);
															}
														},
														{
															render: (_, { scope, expiresAt }) =>
																writable &&
																scope.user !== access.subject && (
																	<Space>
																		{expiresAt && expiresAt <= Date.now() / 1000 ? (
																			<Tag>Expired</Tag>
																		) : (
																			confirm('Keep', scopeName(scope), {
																				action: 'reviewAccess',
																				scope,
																				keep: true
																			})
																		)}
																		{confirm('Revoke', scopeName(scope), {
																			action: 'reviewAccess',
																			scope,
																			keep: false
																		})}
																	</Space>
																)
														}
													]}
												/>
												{data.exclusions
													?.filter(s => matches(s.organization))
													.map(scope => (
														<Space key={scopeId(scope)}>
															<Tag>Blocked</Tag>
															{scopeName(scope)}
															{writable &&
																scope.user !== access.subject &&
																confirm('Restore inheritance', scopeName(scope), {
																	action: 'restoreInheritance',
																	scope
																})}
														</Space>
													))}
												{!!data.exits?.length && (
													<>
														<Typography.Title level={5}>
															Offboarding · all organizations
														</Typography.Title>
														<Typography.Text>
															Confirm each external cleanup after completing it or verifying it does
															not apply. Accounts remain suspended.
														</Typography.Text>
														{data.exits.map(exit => (
															<Space wrap key={exit.user}>
																<strong>{exit.user}</strong>
																{(Object.keys(exitTasks) as (keyof typeof exitTasks)[]).map(
																	task => (
																		<span key={task}>
																			{exit[task] ? (
																				<Tag color="green">{exitTasks[task]}</Tag>
																			) : (
																				platform &&
																				confirm('Confirm ' + exitTasks[task], exit.user, {
																					action: 'confirmExit',
																					value: { ...exit, [task]: true }
																				})
																			)}
																		</span>
																	)
																)}
															</Space>
														))}
													</>
												)}
											</div>
										)
									}
								]
							: []),
						{
							key: 'requests',
							label: 'Requests',
							children: (
								<>
									{writable && access.subject && (
										<Button onClick={() => open({ kind: 'proposal' })}>Request access</Button>
									)}
									<Table
										rowKey="id"
										scroll={{ x: true }}
										dataSource={(data.pending ?? []).filter(
											r =>
												matches(r.binding.scope.organization) ||
												r.binding.scope.user === access.subject
										)}
										locale={{ emptyText: 'No pending invitations or access requests.' }}
										columns={[
											{
												title: 'Type',
												render: (_, r) => (r.invitation ? 'Invitation' : 'Request')
											},
											{ title: 'Membership', render: (_, r) => scopeName(r.binding.scope) },
											{ title: 'Role', render: (_, r) => roles[r.binding.role] },
											{ title: 'Models', render: (_, r) => models(r.binding.allowedModels) },
											{
												title: 'Duration',
												render: (_, r) => (r.hours ? r.hours + ' h' : 'Permanent')
											},
											{
												title: 'Respond by',
												render: (_, r) => new Date(r.deadline * 1000).toLocaleString()
											},
											{
												render: (_, r) => {
													const own = r.binding.scope.user === access.subject;
													return (
														writable && (
															<Space>
																{((r.invitation && own) ||
																	(!r.invitation &&
																		!own &&
																		managedOrgs.has(r.binding.scope.organization))) && (
																	<Button
																		onClick={() =>
																			open({ kind: 'decision', request: r, accept: true })
																		}
																	>
																		{r.invitation ? 'Accept' : 'Approve'}
																	</Button>
																)}
																<Button
																	onClick={() =>
																		open({ kind: 'decision', request: r, accept: false })
																	}
																>
																	{own === r.invitation ? 'Decline' : 'Withdraw'}
																</Button>
															</Space>
														)
													);
												}
											}
										]}
									/>
								</>
							)
						},
						{
							key: 'memberships',
							label: 'Memberships',
							children: (
								<Table
									rowKey={b => JSON.stringify(b.scope)}
									scroll={{ x: true }}
									dataSource={data.bindings.filter(b => matches(b.scope.organization))}
									locale={{ emptyText: 'No memberships. Add a member from Workspaces.' }}
									columns={[
										{
											title: 'Organization / workspace / user',
											render: (_, b) => scopeName(b.scope)
										},
										{
											title: 'Effective role',
											render: (_, b) => (
												<>
													{roles[b.role]}{' '}
													<Tag>
														{inherited.has(scopeId(b.scope))
															? direct.has(scopeId(b.scope))
																? 'Direct + inherited'
																: 'Inherited from group'
															: 'Direct'}
													</Tag>
													{(!writable ||
														!direct.has(scopeId(b.scope)) ||
														!editable.has(scopeId(b.scope))) && <Tag>Read only</Tag>}
												</>
											)
										},
										{ title: 'Requested models', dataIndex: 'allowedModels', render: models },
										{
											title: 'Expires',
											render: (_, b) =>
												b.expiresAt ? (
													<Tag color={b.expiresAt * 1000 <= Date.now() ? 'red' : 'blue'}>
														{new Date(b.expiresAt * 1000).toLocaleString()}
													</Tag>
												) : (
													'—'
												)
										},
										{
											render: (_, b) => {
												const own = direct.get(scopeId(b.scope));
												const manage = own && editable.has(scopeId(b.scope));
												return (
													writable && (
														<Space wrap>
															{issuable.has(scopeId(b.scope)) && (
																<Button onClick={() => open({ kind: 'key', scope: b.scope })}>
																	Issue key
																</Button>
															)}
															{manage &&
																!b.expiresAt &&
																edit({ kind: 'membership', place: b.scope, value: own })}
															{manage &&
																remove(scopeName(b.scope), {
																	action: 'removeBinding',
																	scope: b.scope
																})}
														</Space>
													)
												);
											}
										}
									]}
								/>
							)
						},
						{
							key: 'keys',
							label: 'Personal keys',
							children: (
								<Table
									rowKey="id"
									scroll={{ x: true }}
									dataSource={data.keys.filter(k => matches(k.scope.organization))}
									locale={{ emptyText: 'No managed keys. Issue a personal key from Memberships.' }}
									columns={[
										{ title: 'Name', dataIndex: 'name' },
										{
											title: 'Organization / workspace / user',
											render: (_, k) => scopeName(k.scope)
										},
										{ title: 'Key ID', dataIndex: 'id' },
										{
											render: (_, k) => (
												<Space>
													{k.activity && (
														<Button onClick={() => setActivity(k.id)}>Activity</Button>
													)}
													{writable &&
														k.revoke !== false &&
														remove(`${scopeName(k.scope)} · ${k.name} (${k.id})`, {
															action: 'revokeKey',
															id: k.id
														})}
												</Space>
											)
										}
									]}
								/>
							)
						}
					]}
				/>
			</Panel>
			{activeKey && (
				<ActivityDialog key={activeKey.id} entry={activeKey} close={() => setActivity(undefined)} />
			)}
			{editor && (
				<AccessEditor
					editor={editor.form}
					self={access.platformAdmin ? null : access.subject}
					data={data}
					saving={saving}
					error={error}
					save={save}
					close={() => {
						setEditor(undefined);
						setError(undefined);
					}}
				/>
			)}
			{showSecret && (
				<Modal
					open
					title="Copy your personal key"
					footer={
						<Button type="primary" onClick={() => setSecret(undefined)}>
							Done
						</Button>
					}
					onCancel={() => setSecret(undefined)}
				>
					<p>This key is shown only once. Store it in a safe place.</p>
					<Typography.Paragraph copyable code>
						{secret.value}
					</Typography.Paragraph>
				</Modal>
			)}
		</div>
	);
}

function parsePeople(value: string) {
	// Spreadsheet paste may append a newline. Tabs, even at the very start
	// or end of a row, are structural and must never be trimmed away.
	return value
		.replace(/\r?\n$/, '')
		.split(/\r?\n/)
		.map(row => {
			const cells = row.split('\t');
			if (cells.length !== 2) return { id: '', name: '' };
			return { id: cells[0].trim(), name: cells[1].trim() };
		});
}

function placeLabel(org: string, workspace: string) {
	return org.includes('/') ||
		workspace.includes('/') ||
		org.includes('"') ||
		workspace.includes('"')
		? JSON.stringify([org, workspace])
		: `${org} / ${workspace}`;
}

type Fields = {
	hours?: number;
	organization: string;
	workspace: string;
	kind: Group['kind'];
	grants?: Group['grants'];
	parent?: string;
	people: string;
	destination: string;
	name: string;
	id: string;
	admins?: string[];
	provisioner?: string;
	members?: string[];
	allowedModels?: string[];
	role: Role;
	user: string;
};
function AccessEditor({
	editor: e,
	self,
	data,
	saving,
	error,
	save,
	close
}: {
	editor: Editor;
	self: string | null;
	data: Directory;
	saving: boolean;
	error?: string;
	save: (c: Change) => void;
	close: () => void;
}) {
	const [form] = Form.useForm<Fields>();
	const affected =
		e.kind === 'membership'
			? e.value?.scope
			: e.kind === 'confirm' && e.change.action === 'removeBinding'
				? e.change.scope
				: undefined;
	const inherited = affected && data.inherited?.some(s => scopeId(s) === scopeId(affected));
	const direct =
		affected &&
		(data.directBindings ?? data.bindings).find(b => scopeId(b.scope) === scopeId(affected));
	const synced = e.kind === 'group' && managedGroup(data, e.value);
	const existing = 'value' in e && !!e.value;
	const org =
		e.kind === 'membership'
			? data.organizations.find(o => o.id === e.place.organization)
			: undefined;
	const groupOrg =
		e.kind === 'group' ? data.organizations.find(o => o.id === e.organization) : undefined;
	const manage = org && data.permissions.manageWorkspaces.includes(org.id);
	const users = data.users.map(option);
	const eligible = new Set([...(org?.members ?? []), ...(org?.admins ?? [])]);
	const assigned = new Set(
		e.kind === 'membership'
			? (data.directBindings ?? data.bindings)
					.filter(b => samePlace(b.scope, e.place))
					.map(b => b.scope.user)
			: []
	);
	const title =
		e.kind === 'proposal'
			? e.place
				? 'Invite member'
				: 'Request access'
			: e.kind === 'decision'
				? e.accept
					? 'Confirm grant'
					: 'Close request'
				: e.kind === 'onboard'
					? 'Onboard people'
					: e.kind === 'lifecycle'
						? `${lifecycle[e.action]} user`
						: e.kind === 'confirm'
							? (e.title ??
								(isArchive(e.change)
									? 'Archive'
									: e.change.action === 'revokeKey'
										? 'Revoke key'
										: 'Remove'))
							: e.kind === 'key'
								? 'Issue key'
								: (existing ? 'Edit ' : 'Add ') + e.kind;
	const submit = (fields: Fields) => {
		const { name, id, allowedModels = [], admins = [], members = [], user, role } = fields;
		switch (e.kind) {
			case 'decision':
				return save({ action: 'decideAccess', id: e.request.id, accept: e.accept });
			case 'proposal': {
				const scope = e.place
					? { ...e.place, user }
					: {
							organization: fields.organization,
							workspace: fields.workspace,
							user: data.principal.subject ?? ''
						};
				return save({
					action: 'proposeAccess',
					invitation: !!e.place,
					binding: { scope, role, allowedModels },
					hours: fields.hours ?? undefined
				});
			}
			case 'lifecycle':
				return save({ action: e.action, id: e.id });
			case 'onboard': {
				const target = data.workspaces.find(
					w => placeId({ organization: w.organization, workspace: w.id }) === fields.destination
				);
				if (!target) return;
				return save({
					action: 'onboard',
					users: parsePeople(fields.people),
					organization: target.organization,
					workspace: target.id,
					role,
					allowedModels
				});
			}
			case 'group':
				return save({
					action: 'saveGroup',
					value: {
						organization: e.organization,
						id,
						name,
						kind: fields.kind,
						parent: fields.parent,
						members,
						grants: (fields.grants ?? []).map(g => ({ ...g, allowedModels: g.allowedModels ?? [] }))
					}
				});
			case 'user':
				return save({ action: 'saveUser', value: { id, name } });
			case 'organization':
				return save({
					action: 'saveOrganization',
					value: {
						id,
						name,
						allowedModels,
						admins,
						members,
						provisioner: fields.provisioner?.trim() || undefined
					}
				});
			case 'workspace':
				return save({
					action: 'saveWorkspace',
					value: { id, name, organization: e.organization, allowedModels }
				});
			case 'membership':
				return save({
					action: 'saveBinding',
					value: { scope: { ...e.place, user }, role, allowedModels }
				});
			case 'key':
				return save({ action: 'issueKey', name, scope: e.scope });
			case 'confirm':
				return save(e.change);
		}
	};
	const initial =
		e.kind === 'onboard' || e.kind === 'proposal'
			? { role: 'viewer' as const }
			: e.kind === 'membership'
				? {
						role: e.value?.role ?? 'viewer',
						allowedModels: e.value?.allowedModels,
						user: e.value?.scope.user
					}
				: e.kind === 'group'
					? (e.value ?? { kind: 'department' as const })
					: 'value' in e
						? e.value
						: {};
	return (
		<Modal
			open
			title={title}
			confirmLoading={saving}
			okText={
				e.kind === 'lifecycle'
					? lifecycle[e.action]
					: e.kind === 'confirm' || e.kind === 'key'
						? title
						: 'Save'
			}
			okButtonProps={{
				danger:
					(e.kind === 'confirm' &&
						(!e.title || (e.change.action === 'reviewAccess' && !e.change.keep))) ||
					(e.kind === 'lifecycle' && e.action !== 'resumeUser')
			}}
			onOk={() => form.submit()}
			onCancel={() => !saving && close()}
		>
			{error && <Alert type="error" message={error} />}
			{direct && (
				<Alert
					type="info"
					message={`Direct role · ${roles[direct.role]} · ${scopeName(direct.scope)}`}
					description={
						inherited
							? 'Group access remains. The effective role and model grants may change. Other workspaces are unaffected.'
							: e.kind === 'confirm'
								? direct.expiresAt
									? 'This removes temporary access and revokes managed keys in this workspace only.'
									: 'Revoke any keys in this workspace first. This removes access to this workspace only.'
								: 'Changes apply only to this workspace.'
					}
				/>
			)}
			<Form
				form={form}
				layout="vertical"
				initialValues={initial}
				onFinish={submit}
				disabled={saving}
			>
				{e.kind === 'proposal' && (
					<>
						{e.place ? (
							<>
								<p>{placeLabel(e.place.organization, e.place.workspace)}</p>
								<Form.Item name="user" label="Recipient subject" rules={required}>
									<Input maxLength={256} />
								</Form.Item>
							</>
						) : (
							<>
								<Form.Item name="organization" label="Organization ID" rules={required}>
									<Input />
								</Form.Item>
								<Form.Item name="workspace" label="Workspace ID" rules={required}>
									<Input />
								</Form.Item>
							</>
						)}
						<Form.Item name="role" label="Management role" rules={required}>
							<Select options={Object.entries(roles).map(([value, label]) => ({ value, label }))} />
						</Form.Item>
						<Form.Item
							name="hours"
							label="Duration in hours"
							extra="Leave empty for permanent access. Pending requests expire after seven days."
							rules={[{ type: 'integer', min: 1, max: 2160 }]}
						>
							<InputNumber min={1} max={2160} precision={0} />
						</Form.Item>
					</>
				)}
				{e.kind === 'decision' && (
					<>
						<p>{scopeName(e.request.binding.scope)}</p>
						<p>
							{roles[e.request.binding.role]} ·{' '}
							{e.request.hours ? e.request.hours + ' h' : 'Permanent'} ·{' '}
							{models(e.request.binding.allowedModels)}
						</p>
					</>
				)}
				{e.kind === 'lifecycle' && (
					<>
						<Typography.Paragraph>
							Subject <strong>{e.id}</strong>
						</Typography.Paragraph>
						<Alert
							type={e.action === 'resumeUser' ? 'info' : 'warning'}
							message={
								e.action === 'offboardUser'
									? 'Suspend management access, remove all organization assignments and workspace roles, and permanently revoke database keys. File keys must be removed first. The identity provider account is unchanged.'
									: e.action === 'resumeUser'
										? 'Require a new sign-in. Only current memberships and retained keys will work. Revoked keys remain revoked.'
										: 'Block directory sessions and scoped model access in all organizations. Memberships and keys are retained.'
							}
						/>
						<p>
							{
								data.organizations.filter(o => o.admins.includes(e.id) || o.members.includes(e.id))
									.length
							}{' '}
							organizations · {data.bindings.filter(b => b.scope.user === e.id).length} memberships
							· {data.keys.filter(k => k.scope.user === e.id).length} database keys
						</p>
						{data.bindings
							.filter(b => b.scope.user === e.id)
							.map(b => (
								<div key={scopeId(b.scope)}>
									{placeLabel(b.scope.organization, b.scope.workspace)} · {roles[b.role]}
								</div>
							))}
						<Typography.Paragraph type="secondary">
							Review IdP sessions, Kubernetes permissions and externally managed credentials
							separately. Directory changes do not revoke them.
						</Typography.Paragraph>
						{e.action === 'offboardUser' && (
							<Form.Item
								name="confirm"
								label="Type the identity subject to confirm"
								rules={[
									{ required: true },
									{
										validator: (_, v) =>
											v === e.id
												? Promise.resolve()
												: Promise.reject(new Error('Subject must match.'))
									}
								]}
							>
								<Input autoComplete="off" />
							</Form.Item>
						)}
					</>
				)}
				{e.kind === 'onboard' && (
					<>
						<Form.Item name="destination" label="Organization / workspace" rules={required}>
							<Select
								showSearch={{ optionFilterProp: 'label' }}
								options={data.workspaces.map(w => ({
									value: placeId({ organization: w.organization, workspace: w.id }),
									label: placeLabel(w.organization, w.id)
								}))}
							/>
						</Form.Item>
						<Form.Item
							name="people"
							label="People"
							extra="Paste up to 100 rows from a spreadsheet. Use a subject and display name separated by a tab. Existing profiles must match. All rows are saved together."
							rules={[
								...required,
								{
									validator: (_, v: string) => {
										const people = parsePeople(v || '');
										return people.length > 100 ||
											people.some(u => !u.id || !u.name) ||
											new Set(people.map(u => u.id)).size !== people.length
											? Promise.reject(
													new Error('Enter two tab-separated columns and a unique subject per row.')
												)
											: Promise.resolve();
									}
								}
							]}
						>
							<Input.TextArea rows={4} placeholder="Subject    Display name" />
						</Form.Item>
						<Form.Item name="role" label="Management role" rules={required}>
							<Select options={Object.entries(roles).map(([value, label]) => ({ value, label }))} />
						</Form.Item>
					</>
				)}
				{e.kind === 'confirm' && (
					<p>
						{title} <strong>{e.label}</strong>?
						{e.change.action === 'applySync' &&
							' Deactivation removes workspace roles and revokes managed keys in this organization.'}
						{isArchive(e.change) &&
							' This removes the item from active use. Its ID stays reserved for historical records. This cannot be undone.'}
					</p>
				)}
				{e.kind === 'key' && <p>{scopeName(e.scope)}</p>}
				{e.kind === 'workspace' && <p>Organization · {e.organization}</p>}
				{(e.kind === 'user' ||
					e.kind === 'organization' ||
					e.kind === 'group' ||
					e.kind === 'workspace') && (
					<Form.Item
						name="id"
						label={e.kind === 'user' ? 'Identity subject (sub)' : 'ID'}
						rules={[
							...required,
							{
								validator: (_, id) => {
									const duplicate =
										e.kind === 'user'
											? data.users.some(u => u.id === id)
											: e.kind === 'organization'
												? data.organizations.some(o => o.id === id)
												: (e.kind === 'group' ? (data.groups ?? []) : data.workspaces).some(
														w => w.organization === e.organization && w.id === id
													);
									return !existing && duplicate
										? Promise.reject(new Error('This ID already exists.'))
										: Promise.resolve();
								}
							}
						]}
					>
						<Input disabled={existing} maxLength={256} />
					</Form.Item>
				)}
				{e.kind !== 'proposal' &&
					e.kind !== 'decision' &&
					e.kind !== 'membership' &&
					e.kind !== 'confirm' &&
					e.kind !== 'onboard' &&
					e.kind !== 'lifecycle' && (
						<Form.Item label="Name" name="name" rules={required}>
							<Input disabled={synced} maxLength={e.kind === 'key' ? 128 : 256} />
						</Form.Item>
					)}
				{e.kind === 'group' && groupOrg && (
					<>
						<Form.Item name="kind" label="Type" rules={required}>
							<Select
								disabled={synced}
								options={[
									{ value: 'department', label: 'Department' },
									{ value: 'group', label: 'Group' }
								]}
							/>
						</Form.Item>
						<Form.Item
							name="parent"
							label="Parent department"
							extra="Members inherit workspace roles and model grants from every parent."
						>
							<Select
								allowClear
								options={(data.groups ?? [])
									.filter(
										g =>
											g.kind === 'department' &&
											g.organization === e.organization &&
											g.id !== e.value?.id
									)
									.map(option)}
							/>
						</Form.Item>
						<Form.Item name="members" label="Direct members">
							<Select
								disabled={synced}
								mode="multiple"
								options={users.filter(
									u => groupOrg.members.includes(u.value) || groupOrg.admins.includes(u.value)
								)}
							/>
						</Form.Item>
						<Form.List name="grants">
							{(items, { add, remove }) => (
								<>
									{items.map(({ key, name }) => (
										<div key={key}>
											<Space align="start">
												<Form.Item name={[name, 'workspace']} label="Workspace" rules={required}>
													<Select
														style={{ minWidth: 170 }}
														options={data.workspaces
															.filter(w => w.organization === e.organization)
															.map(option)}
													/>
												</Form.Item>
												<Form.Item name={[name, 'role']} label="Management role" rules={required}>
													<Select
														style={{ minWidth: 160 }}
														options={Object.entries(roles).map(([value, label]) => ({
															value,
															label
														}))}
													/>
												</Form.Item>
												<Button type="link" danger onClick={() => remove(name)}>
													Remove
												</Button>
											</Space>
											<Form.Item name={[name, 'allowedModels']} label="Exact model names">
												<Select mode="tags" tokenSeparators={[',']} />
											</Form.Item>
										</div>
									))}
									<Button onClick={() => add({ role: 'viewer', allowedModels: [] })}>
										Add workspace grant
									</Button>
								</>
							)}
						</Form.List>
					</>
				)}
				{(e.kind === 'group' || (e.kind === 'confirm' && e.change.action === 'removeGroup')) && (
					<p>
						Removing the last grant for a workspace permanently revokes that member’s database keys
						in it.
					</p>
				)}
				{e.kind === 'organization' && (
					<>
						<Form.Item
							name="provisioner"
							label="SCIM service subject"
							extra="Use the dedicated OIDC subject of your provisioning service. Leave empty to disable sync."
						>
							<Input maxLength={256} />
						</Form.Item>
						<Form.Item
							name="admins"
							label="Organization administrators"
							extra={
								e.value?.admins.length
									? 'Assign an active replacement before removing the last administrator.'
									: undefined
							}
						>
							<Select mode="multiple" options={users} />
						</Form.Item>
						<Form.Item
							name="members"
							label="Eligible members"
							extra="Add users here before assigning workspace roles."
						>
							<Select mode="multiple" options={users} />
						</Form.Item>
					</>
				)}
				{e.kind === 'membership' && (
					<>
						<p>
							{e.place.organization} / {e.place.workspace}
						</p>
						<Form.Item
							name="user"
							label="Member subject"
							rules={[
								...required,
								{
									validator: (_, user) =>
										!existing && assigned.has(user)
											? Promise.reject(new Error('Edit the existing membership instead.'))
											: Promise.resolve()
								}
							]}
						>
							{manage ? (
								<Select
									disabled={existing}
									options={users.filter(
										u =>
											eligible.has(u.value) &&
											(existing || (u.value !== self && !assigned.has(u.value)))
									)}
								/>
							) : (
								<Input
									disabled={existing}
									placeholder="Subject of an eligible organization member"
								/>
							)}
						</Form.Item>
						<Form.Item name="role" label="Management role" rules={required}>
							<Select
								options={Object.entries(roles)
									.filter(([r]) => manage || r !== 'workspaceAdmin')
									.map(([value, label]) => ({ value, label }))}
							/>
						</Form.Item>
					</>
				)}
				{(e.kind === 'proposal' ||
					e.kind === 'organization' ||
					e.kind === 'workspace' ||
					e.kind === 'membership' ||
					e.kind === 'onboard') && (
					<Form.Item
						name="allowedModels"
						label="Allowed models"
						extra={
							e.kind === 'proposal' || e.kind === 'membership' || e.kind === 'onboard'
								? 'Enter exact names. Organization and workspace limits apply. Empty grants no additional models.'
								: 'Enter model names or patterns such as team/*. Empty denies access.'
						}
					>
						<Select
							mode="tags"
							tokenSeparators={[',']}
							placeholder="Type a model and press Enter"
						/>
					</Form.Item>
				)}
			</Form>
		</Modal>
	);
}

function ActivityDialog({ entry, close }: { entry: Directory['keys'][number]; close: () => void }) {
	const query = useQuery({
		queryKey: ['keyActivity', entry.scope, entry.id],
		queryFn: () => getKeyActivity(entry.id),
		gcTime: 0,
		retry: false,
		refetchInterval: 15000
	});
	const data = query.isError ? undefined : query.data;
	return (
		<Modal open width={780} onCancel={close} footer={null} title={`Activity · ${entry.name}`}>
			<p>{scopeName(entry.scope)}</p>
			{query.isError && <Alert type="error" message={query.error.message} />}
			{query.isPending && <Table loading columns={[]} />}
			{data?.budgets && (
				<>
					<Typography.Title level={5}>Current budgets</Typography.Title>
					<Table
						size="small"
						rowKey="name"
						dataSource={data.budgets}
						pagination={false}
						locale={{ emptyText: 'No budgets configured for this key.' }}
						columns={[
							{ title: 'Budget', dataIndex: 'name' },
							{
								title: 'Used / limit',
								render: (_, b) => (
									<Tag color={b.usage.exceeded ? 'red' : 'default'}>
										{b.usage.used} / {b.limit.amount} {b.limit.unit}
									</Tag>
								)
							},
							{ title: 'Remaining', render: (_, b) => b.usage.remaining },
							{ title: 'When exceeded', dataIndex: 'onBudgetExceeded' }
						]}
					/>
				</>
			)}
			{data?.logs === null && <Alert type="info" message="Request logging is disabled." />}
			{data?.logs && (
				<>
					<Typography.Title level={5}>Last 50 requests</Typography.Title>
					<Table
						size="small"
						rowKey="id"
						dataSource={data.logs}
						scroll={{ x: true }}
						pagination={{ pageSize: 10, showSizeChanger: false }}
						columns={[
							{ title: 'Completed', render: (_, r) => new Date(r.completedAt).toLocaleString() },
							{ title: 'Model', render: (_, r) => r.model ?? '—' },
							{ title: 'Status', render: (_, r) => r.status ?? '—' },
							{ title: 'Tokens', render: (_, r) => r.usage.totalTokens ?? '—' },
							{ title: 'USD', render: (_, r) => r.cost ?? '—' }
						]}
					/>
				</>
			)}
		</Modal>
	);
}
