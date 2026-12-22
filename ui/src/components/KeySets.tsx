import { useQuery } from '@tanstack/react-query';
import { Button, Dropdown, Input, Table } from 'antd';
import { Check, ChevronDown, EllipsisVertical, KeyRound, Plus, Search, Trash2 } from 'lucide-react';
import { type FormEvent, useEffect, useRef, useState } from 'react';

import { ApiError, requestJson, requestText } from '@/api/base';
import type { Session } from '@/api/governance';
import { CopyButton } from '@/components/CopyButton';
import { GovernancePanel } from '@/components/GovernancePanel';
import { ConfirmDialog, Field, PageHeader, StatusBanner } from '@/components/Primitives';
import '@/components/KeySets.css';

type KeyRow = {
	namespace: string;
	keySet: string;
	id: string;
	metadata: Record<string, string>;
	legacy: boolean;
	upgradable: boolean;
	resourceVersion: string;
	editable: boolean;
};
type KeyList = {
	cluster: string;
	user: string;
	writable: boolean;
	partial: boolean;
	fine: boolean;
	items: KeyRow[];
};
type KeyRef = Pick<KeyRow, 'id' | 'namespace' | 'keySet'>;
function editable(data: KeyList, key: KeyRef) {
	return (
		data.writable &&
		data.items.some(
			row =>
				row.editable &&
				row.namespace === key.namespace &&
				row.keySet === key.keySet &&
				row.id === key.id
		)
	);
}
type Issued = { id: string; key: string };
const endpoint = '/api/config/virtual-keys';
const headers = { 'X-Requested-With': 'agentgateway' };
const createLabel = 'Create Virtual API Key';
const columns = [
	['Key ID', 'id'],
	['Group', 'group'],
	['User', 'user'],
	['Provider', 'provider'],
	['Model', 'model'],
	['Model Family', 'modelFamily'],
	['Key Set', 'keySet']
] as const;
function display(row: KeyRow, field: string) {
	if (field === 'id') return row.id;
	if (field === 'keySet') return row.keySet;
	return row.metadata[field] || '—';
}
export function KeySets({ session }: { session: Session }) {
	const query = useQuery({
		queryKey: ['virtual-keys', session],
		queryFn: ({ signal }) => requestJson<KeyList>(endpoint, { signal, cache: 'no-store' }),
		gcTime: 0,
		retry: false,
		refetchOnWindowFocus: 'always',
		refetchInterval: 10000
	});
	if (query.isLoading) return <StatusBanner state="loading" title="Loading keys" />;
	if (query.error || query.data?.user !== session.user)
		return (
			<StatusBanner
				state="bad"
				title="Access unavailable"
				action={<Button onClick={() => void query.refetch()}>Retry</Button>}
			/>
		);
	return (
		<KeyListPage
			key={query.data.cluster}
			session={session}
			data={query.data}
			refresh={async () => {
				const result = await query.refetch();
				return result.isSuccess ? result.data : undefined;
			}}
		/>
	);
}

function KeyListPage({
	session,
	data,
	refresh
}: {
	session: Session;
	data: KeyList;
	refresh: () => Promise<KeyList | undefined>;
}) {
	const [search, setSearch] = useState('');
	const [page, setPage] = useState<'list' | 'create' | 'legacy'>('list');
	const [issued, setIssued] = useState<Issued & KeyRef>();
	const [remove, setRemove] = useState<KeyRow>();
	const [busy, setBusy] = useState(false);
	const [error, setError] = useState('');
	const writable = data.writable && session.permissions.virtualKeys?.includes('create');
	const canReveal = !!(writable && issued && editable(data, issued));
	const canDelete = !!(writable && remove && editable(data, remove));
	useEffect(() => {
		if (!canReveal) setIssued(undefined);
		if (!canDelete) setRemove(undefined);
	}, [canReveal, canDelete]);
	const target = { actor: session.user, cluster: data.cluster };
	const legacy = data.items.filter(row => row.legacy).length;
	const upgrades = data.items.filter(row => row.upgradable);
	async function upgrade() {
		const sets = new Map<string, KeyRow[]>();
		for (const row of upgrades) {
			const name = row.namespace + '/' + row.keySet;
			const entries = sets.get(name) ?? [];
			entries.push(row);
			sets.set(name, entries);
		}
		for (const rows of sets.values()) {
			const { namespace, keySet, resourceVersion } = rows[0];
			await requestText(endpoint, {
				method: 'PATCH',
				headers: { ...headers, 'If-Match': resourceVersion },
				body: JSON.stringify({ ...target, namespace, keySet, ids: rows.map(row => row.id) })
			});
		}
		return undefined;
	}
	const mayBind = !!session.permissions.roles;
	const message = error && <StatusBanner state="bad" title={error} />;
	function back() {
		setPage('list');
		setError('');
	}
	function dismiss() {
		setIssued(undefined);
	}
	async function mutate(change: () => Promise<(Issued & KeyRef) | undefined>) {
		if (busy) return;
		setBusy(true);
		setError('');
		try {
			const result = await change();
			const latest = await refresh();
			back();
			if (
				result &&
				latest?.user === session.user &&
				latest.cluster === data.cluster &&
				editable(latest, result)
			)
				setIssued(result);
		} catch (e) {
			void refresh();
			const status = e instanceof ApiError ? e.status : 0;
			setError(
				status === 409
					? 'Key set changed, unavailable or key ID already exists. Check the list before retrying.'
					: status === 403
						? 'Access denied. Check the namespace, user and group.'
						: status === 422 || status === 400
							? 'Check the key ID, key set and metadata. Reserved fields are not allowed.'
							: 'Could not confirm the change. Refresh before retrying.'
			);
		} finally {
			setBusy(false);
			setRemove(undefined);
		}
	}
	if (page === 'legacy' && mayBind)
		return (
			<div className="page-stack">
				<div>
					<Button onClick={back}>Virtual Keys</Button>
				</div>
				<GovernancePanel kind="roles" />
			</div>
		);
	if (page === 'create' && writable)
		return (
			<CreateKey
				session={session}
				fine={data.fine}
				busy={busy}
				cancel={back}
				error={message}
				submit={entry =>
					void mutate(async () => {
						// Only keep the one-time response in this mounted view.
						const result = await requestJson<Issued>(endpoint, {
							method: 'POST',
							headers,
							body: JSON.stringify({ ...target, ...entry }),
							cache: 'no-store'
						});
						return { ...result, namespace: entry.namespace, keySet: entry.keySet };
					})
				}
			/>
		);
	const term = search.trim().toLowerCase();
	const rows = data.items
		.filter(r =>
			[r.id, r.keySet, r.namespace, ...Object.entries(r.metadata).flat()].some(v =>
				v.toLowerCase().includes(term)
			)
		)
		.sort((a, b) => a.id.localeCompare(b.id));
	return (
		<div className="page-stack key-sets">
			<h1>
				<KeyRound size={16} /> Virtual Keys
			</h1>
			<PageHeader
				title="Virtual API Keys"
				description="Read-only metadata. Raw key values are never exposed."
				actions={
					<>
						{writable && (
							<Button
								type="primary"
								disabled={busy}
								icon={<Plus size={16} />}
								onClick={() => {
									setError('');
									setPage('create');
								}}
							>
								{createLabel}
							</Button>
						)}
						<Dropdown
							trigger={['click']}
							menu={{
								items: [
									{ key: 'refresh', label: 'Refresh', onClick: refresh },
									...(mayBind
										? [
												{
													key: 'legacy',
													label: 'Legacy bindings',
													onClick: () => setPage('legacy')
												}
											]
										: [])
								]
							}}
						>
							<Button type="text" aria-label="Key actions" icon={<EllipsisVertical size={16} />} />
						</Dropdown>
					</>
				}
			/>
			{message}
			{data.partial && (
				<StatusBanner state="warn" title="Some namespaces or permissions are unavailable." />
			)}
			{legacy > 0 && (
				<StatusBanner
					state="warn"
					title={`${legacy} ${legacy === 1 ? 'key uses' : 'keys use'} an older format, so their custom fields don't reach traces or budgets.`}
					action={
						writable && upgrades.length > 0 ? (
							<Button loading={busy} onClick={() => void mutate(upgrade)}>
								{upgrades.length === 1 ? 'Update key' : 'Update keys'}
							</Button>
						) : undefined
					}
				>
					{(!writable || upgrades.length < legacy) &&
						'Contact an administrator to update keys you cannot manage.'}
				</StatusBanner>
			)}
			<Input
				allowClear
				className="key-search"
				prefix={<Search size={18} />}
				value={search}
				onChange={e => setSearch(e.target.value)}
				placeholder="Search by key, group, user, or custom metadata..."
				aria-label="Search virtual keys"
			/>
			<Table<KeyRow>
				rowKey={row => [row.namespace, row.keySet, row.id].join('/')}
				dataSource={rows}
				pagination={false}
				scroll={{ x: 880 }}
				columns={[
					...columns.map(([title, field]) => ({
						title,
						key: field,
						sorter: (a: KeyRow, b: KeyRow) => display(a, field).localeCompare(display(b, field)),
						render: (_: unknown, row: KeyRow) => (
							<span>
								{display(row, field)}
								{field === 'keySet' && <small>{row.namespace}</small>}
							</span>
						)
					})),
					...(writable && rows.some(r => r.editable)
						? [
								{
									key: 'actions',
									width: 48,
									render: (_: unknown, row: KeyRow) =>
										row.editable && (
											<Button
												type="text"
												aria-label={`Delete ${row.id}`}
												icon={<Trash2 size={15} />}
												disabled={busy}
												onClick={() => setRemove(row)}
											/>
										)
								}
							]
						: [])
				]}
			/>
			{canReveal && issued && (
				<ConfirmDialog
					title="Virtual API Key created"
					confirmLabel="Done"
					cancelLabel={null}
					onCancel={dismiss}
					onConfirm={dismiss}
				>
					<p>Copy the key for {issued.id} now. You won’t be able to see it again.</p>
					<div className="key-once">
						<code>{issued.key}</code>
						<CopyButton value={issued.key} layout="key" />
					</div>
				</ConfirmDialog>
			)}
			{canDelete && remove && (
				<ConfirmDialog
					title={`Delete ${remove.id}?`}
					destructive
					confirmLabel="Delete"
					confirmDisabled={busy}
					onCancel={() => {
						if (!busy) setRemove(undefined);
					}}
					onConfirm={() =>
						void mutate(async () => {
							const { namespace, keySet, id, resourceVersion } = remove;
							await requestText(endpoint, {
								method: 'DELETE',
								headers: { ...headers, 'If-Match': resourceVersion },
								body: JSON.stringify({ ...target, namespace, keySet, id })
							});
							return undefined;
						})
					}
				>
					This revokes the key in {remove.namespace}/{remove.keySet}.
				</ConfirmDialog>
			)}
		</div>
	);
}

function CreateKey({
	session,
	fine,
	busy,
	cancel,
	error,
	submit
}: {
	session: Session;
	fine: boolean;
	busy: boolean;
	cancel: () => void;
	error: React.ReactNode;
	submit: (entry: Pick<KeyRow, 'id' | 'keySet' | 'namespace' | 'metadata'>) => void;
}) {
	const [extra, setExtra] = useState<string[]>([]);
	const next = useRef(0);
	const [invalid, setInvalid] = useState(false);
	function save(event: FormEvent<HTMLFormElement>) {
		event.preventDefault();
		const form = new FormData(event.currentTarget);
		const get = (name: string) => String(form.get(name) ?? '').trim();
		const pairs = [
			['user', get('user')],
			['group', get('group')],
			...extra.map(k => [get('field' + k), get('value' + k)])
		];
		const metadata = Object.fromEntries(pairs);
		if (pairs.length !== Object.keys(metadata).length || pairs.flat().some(v => !v)) {
			setInvalid(true);
			return;
		}
		setInvalid(false);
		submit({ id: get('id'), keySet: get('keySet'), namespace: get('namespace'), metadata });
	}
	return (
		<form onSubmit={save} className="page-stack key-create">
			<h1>
				<KeyRound size={16} /> Virtual Keys <span> / </span> Create
			</h1>
			<PageHeader title={createLabel} />
			<details open>
				<summary>
					<KeyRound size={20} /> Virtual API Key
					<ChevronDown size={18} />
				</summary>
				<div className="key-fields">
					<Field label="Key ID (required)" hint="A unique identifier for this key.">
						<Input required name="id" />
					</Field>
					<Field
						label="Key Set"
						hint="The Secret these keys are grouped under. Created if it does not exist."
					>
						<Input required name="keySet" />
					</Field>
					<Field label="Namespace">
						<Input required name="namespace" defaultValue={session.namespace} />
					</Field>
				</div>
				<h3>Metadata</h3>
				<p>User and group are required. Add optional metadata for additional attribution.</p>
				{fine && (
					<p>
						Self-service keys require your own user and group, use a scoped ID and cannot add
						metadata without manage permission.
					</p>
				)}
				{['User', 'Group'].map(label => (
					<div className="key-meta" key={label}>
						<Input disabled value={label} />
						<Input
							required
							aria-label={label}
							name={label.toLowerCase()}
							defaultValue={fine && label === 'User' ? session.user : ''}
						/>
						<Button
							disabled
							type="text"
							danger
							icon={<Trash2 size={16} />}
							aria-label={'Required ' + label}
						/>
					</div>
				))}
				{extra.map((k, i) => (
					<div className="key-meta" key={k}>
						<Input
							required
							name={'field' + k}
							aria-label={'Metadata name ' + (i + 1)}
							placeholder="Name"
						/>
						<Input
							required
							name={'value' + k}
							aria-label={'Metadata value ' + (i + 1)}
							placeholder="Value"
						/>
						<Button
							type="text"
							danger
							icon={<Trash2 size={16} />}
							aria-label="Remove metadata"
							onClick={() => setExtra(extra.filter(v => v !== k))}
						/>
					</div>
				))}
				<Button
					className="key-add"
					icon={<Plus size={14} />}
					onClick={() => setExtra([...extra, String(next.current++)])}
				>
					Add metadata
				</Button>
			</details>
			{invalid && (
				<StatusBanner state="bad" title="Fill in all metadata and use unique field names." />
			)}
			{error}
			<div className="key-footer">
				<Button onClick={cancel} disabled={busy}>
					Cancel
				</Button>
				<Button type="primary" htmlType="submit" loading={busy} icon={<Check size={15} />}>
					{createLabel}
				</Button>
			</div>
		</form>
	);
}
