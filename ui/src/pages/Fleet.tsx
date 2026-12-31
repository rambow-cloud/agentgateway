import { useQuery } from '@tanstack/react-query';
import { Alert, Button, Input, Modal, Select, Space, Table, Tag, Typography } from 'antd';
import { dump, load } from 'js-yaml';
import { Plus, RefreshCw } from 'lucide-react';
import { useState } from 'react';

import { requestJson } from '@/api/base';
import { lazyEditor } from '@/components/lazyEditor';
import { PageHeader, Panel } from '@/components/Primitives';
import { useRuntimeInfo } from '@/hooks';

const Diff = lazyEditor(() =>
	import('@/components/ConfigDiffMonaco').then(module => module.ConfigDiffMonaco)
);
interface Entry {
	kind: string;
	scopes: string[];
	id?: string;
	value: Record<string, unknown>;
}
interface Release {
	id: string;
	created: number;
	author: string;
	approver: string | null;
	executor: string | null;
	base: number;
	baseline: string;
	deployed: number | null;
	reason: string;
	rollbackOf: string | null;
	discarded: boolean;
	entries: Entry[];
}
interface Instance {
	id: string;
	gateway: string;
	status: string;
	applied: number | null;
	heartbeat: number;
	started: number;
	version: string;
	baseline: string;
	rejection: string | null;
}
interface FleetState {
	fleet: { name: string; gateway: string };
	generation: number;
	head: string | null;
	active: Entry[];
	baseline: string;
	instances: Instance[];
	releases: Release[];
}
type Dialog = {
	mode: 'propose' | 'rollback' | 'review';
	base: number;
	original: Entry[];
	release?: Release;
};
const endpoint = '/api/config/fleet';
const yaml = (entries: Entry[]) => dump(entries, { noRefs: true, sortKeys: true });
const time = (value: number) => new Date(value).toLocaleString();

export function FleetPage() {
	const runtime = useRuntimeInfo({ watchAccess: true });
	const ui = runtime.data?.ui;
	if (runtime.isPending) return null;
	if (!ui?.fleet || !ui.access?.platformAdmin)
		return <Alert type="warning" message="Fleet administration is unavailable." />;
	return (
		<FleetConsole
			key={JSON.stringify([ui.fleet, ui.access.subject])}
			actor={ui.access.subject}
			readOnly={Boolean(ui.configReadOnly)}
		/>
	);
}

function FleetConsole({ actor, readOnly }: { actor: string | null; readOnly: boolean }) {
	const q = useQuery({
		queryKey: ['fleet', actor],
		queryFn: () => requestJson<FleetState>(endpoint),
		retry: false,
		gcTime: 0,
		refetchInterval: 10000
	});
	const [target, setTarget] = useState<string>();
	const [dialog, setDialog] = useState<Dialog>();
	const [draft, setDraft] = useState('');
	const [reason, setReason] = useState('');
	const [error, setError] = useState('');
	const [busy, setBusy] = useState(false);
	if (q.isError)
		return (
			<Alert
				type="error"
				message={q.error.message}
				action={<Button onClick={() => q.refetch()}>Retry</Button>}
			/>
		);
	if (!q.data) return <Table loading columns={[]} />;
	const state = q.data;
	const writable = !!actor && !readOnly;
	const gateways = [
		...new Set([
			...state.instances.map(i => i.gateway),
			...state.active.flatMap(e =>
				e.scopes.filter(s => s.startsWith('gateway:')).map(s => s.slice(8))
			)
		])
	].sort();
	const fleetScope = `fleet:${state.fleet.name}`;
	const scoped = state.active.filter(
		e => !target || e.scopes.includes(fleetScope) || e.scopes.includes(`gateway:${target}`)
	);
	function open(mode: Dialog['mode'], release?: Release) {
		setDraft(yaml(release?.entries ?? state.active));
		setReason('');
		setError('');
		setDialog({ mode, base: state.generation, original: state.active, release });
	}
	async function submit(action: string) {
		if (!dialog || busy) return;
		setBusy(true);
		setError('');
		try {
			const body: Record<string, unknown> = { action };
			if (action === 'propose') {
				const entries = load(draft);
				if (!Array.isArray(entries)) throw new Error('Use a YAML list of scoped resources.');
				body.entries = entries;
			} else body.id = dialog.release?.id;
			if (action === 'rollback' || action === 'propose') body.reason = reason.trim();
			await requestJson(endpoint, {
				method: 'POST',
				headers: {
					'Content-Type': 'application/json',
					'If-Match': String(dialog.base),
					'X-Agentgateway-Expected-Subject': encodeURIComponent(JSON.stringify(actor))
				},
				body: JSON.stringify(body)
			});
			setDialog(undefined);
			setDraft('');
		} catch (e) {
			setError(e instanceof Error ? e.message : String(e));
		} finally {
			setBusy(false);
			void q.refetch();
		}
	}
	const review = dialog?.release;
	const stale = dialog?.base !== state.generation;
	const needsReason = dialog?.mode === 'propose' || dialog?.mode === 'rollback';
	const status = (r: Release) =>
		r.discarded
			? 'Discarded'
			: r.deployed != null
				? r.id === state.head
					? 'Active'
					: 'Replaced'
				: r.base !== state.generation || r.baseline !== state.baseline
					? 'Stale'
					: r.approver
						? 'Approved'
						: 'Awaiting approval';
	const changes = review && writable && dialog?.mode === 'review' && (
		<>
			{review.author === actor && !review.discarded && review.deployed == null && (
				<Button danger disabled={busy} loading={busy} onClick={() => submit('discard')}>
					Discard
				</Button>
			)}
			{review.author !== actor && status(review) === 'Awaiting approval' && (
				<Button
					type="primary"
					disabled={stale || busy}
					loading={busy}
					onClick={() => submit('approve')}
				>
					Approve
				</Button>
			)}
			{status(review) === 'Approved' && (
				<Button
					type="primary"
					disabled={stale || busy}
					loading={busy}
					onClick={() => submit('publish')}
				>
					Publish
				</Button>
			)}
			{status(review) === 'Active' && (
				<Button danger disabled={busy} onClick={() => open('rollback', review)}>
					Emergency rollback
				</Button>
			)}
		</>
	);
	return (
		<>
			<PageHeader
				title={`Fleet · ${state.fleet.name}`}
				description={`Serving gateway ${state.fleet.gateway} · Desired generation ${state.generation}`}
				actions={
					<Space wrap>
						<Select
							aria-label="View gateway"
							allowClear
							placeholder="All gateways"
							style={{ minWidth: 170 }}
							value={target}
							options={gateways.map(g => ({ value: g, label: g }))}
							onChange={setTarget}
						/>
						<Button icon={<RefreshCw size={15} />} onClick={() => q.refetch()}>
							Refresh
						</Button>
						{writable && (
							<Button type="primary" icon={<Plus size={15} />} onClick={() => open('propose')}>
								New proposal
							</Button>
						)}
					</Space>
				}
			/>
			{!writable && (
				<Alert
					type="info"
					message="Release changes require a signed-in administrator on a writable instance."
				/>
			)}
			<Panel>
				<Typography.Title level={4}>Instances</Typography.Title>
				<Table
					rowKey="id"
					scroll={{ x: true }}
					dataSource={state.instances.filter(i => !target || i.gateway === target)}
					columns={[
						{
							title: 'Gateway',
							render: (_, i) => (
								<>
									<strong>{i.gateway}</strong>
									<br />
									<Typography.Text type="secondary" title={i.id}>
										{i.id.slice(0, 8)} · {i.version}
									</Typography.Text>
								</>
							)
						},
						{
							title: 'Status',
							render: (_, i) => (
								<>
									<Tag
										color={
											i.status === 'Up to date'
												? 'green'
												: i.status === 'Rejected'
													? 'red'
													: 'orange'
										}
									>
										{i.status}
									</Tag>
									{i.rejection}
								</>
							)
						},
						{
							title: 'Applied / desired',
							render: (_, i) => `${i.applied ?? '—'} / ${state.generation}`
						},
						{
							title: 'Baseline',
							render: (_, i) => <code title={i.baseline}>{i.baseline.slice(0, 12)}</code>
						},
						{ title: 'Started', render: (_, i) => time(i.started) },
						{ title: 'Last report', render: (_, i) => time(i.heartbeat) }
					]}
				/>
			</Panel>
			<Panel>
				<Typography.Title level={4}>Published resources</Typography.Title>
				<Table
					scroll={{ x: true }}
					rowKey={e => JSON.stringify([e.kind, e.id, e.value, e.scopes])}
					dataSource={scoped}
					columns={[
						{ title: 'Kind', dataIndex: 'kind' },
						{ title: 'Resource', render: (_, e) => String(e.id ?? e.value.id ?? e.value.name) },
						{ title: 'Scope', render: (_, e) => e.scopes.map(s => <Tag key={s}>{s}</Tag>) }
					]}
				/>
			</Panel>
			<Panel>
				<Typography.Title level={4}>Releases</Typography.Title>
				<Table
					rowKey="id"
					scroll={{ x: true }}
					dataSource={state.releases}
					columns={[
						{ title: 'Proposed', render: (_, r) => time(r.created) },
						{
							title: 'Release',
							render: (_, r) => (
								<Button type="link" onClick={() => open('review', r)}>
									{r.id.slice(0, 8)}
								</Button>
							)
						},
						{
							title: 'Change',
							render: (_, r) => (
								<>
									{r.rollbackOf && <Tag>Rollback</Tag>}
									{r.reason}
								</>
							)
						},
						{ title: 'Author', dataIndex: 'author' },
						{ title: 'Approver', render: (_, r) => r.approver ?? '—' },
						{ title: 'Published by', render: (_, r) => r.executor ?? '—' },
						{ title: 'Status', render: (_, r) => <Tag>{status(r)}</Tag> },
						{ title: 'Generation', render: (_, r) => r.deployed ?? r.base }
					]}
				/>
			</Panel>
			{dialog && (
				<Modal
					open
					width={940}
					title={
						dialog.mode === 'propose'
							? 'New fleet proposal'
							: dialog.mode === 'rollback'
								? 'Restore the previous release'
								: `Release ${review?.id}`
					}
					onCancel={() => {
						if (!busy) {
							setDialog(undefined);
							setDraft('');
						}
					}}
					footer={
						<Space wrap>
							<Button disabled={busy} onClick={() => setDialog(undefined)}>
								Close
							</Button>
							{changes}
							{needsReason && (
								<Button
									loading={busy}
									disabled={stale || !reason.trim()}
									type="primary"
									danger={dialog.mode === 'rollback'}
									onClick={() => submit(dialog.mode)}
								>
									{dialog.mode === 'rollback' ? 'Roll back' : 'Submit for approval'}
								</Button>
							)}
						</Space>
					}
				>
					{error && <Alert type="error" message={error} />}
					{stale && (
						<Alert
							type="warning"
							message="The configuration changed. Reopen to review the current generation."
						/>
					)}
					{dialog.mode === 'propose' && (
						<>
							<p>
								Submit the complete fleet resource list. Removing an entry removes it on
								publication. Keep credentials in the gateway file or secret references.
							</p>
							<Button
								onClick={() => {
									try {
										const entries = load(draft);
										if (!Array.isArray(entries)) throw new Error('Expected a list');
										setDraft(
											yaml([
												...entries,
												{
													kind: 'traffic.gateway',
													scopes: [target ? `gateway:${target}` : fleetScope],
													value: { name: 'preview', port: 8080 }
												}
											])
										);
										setError('');
									} catch {
										setError('Fix the YAML list before adding an example.');
									}
								}}
							>
								Add example for {target ?? 'the fleet'}
							</Button>
							<Input.TextArea
								aria-label="Fleet resources"
								value={draft}
								rows={14}
								style={{ fontFamily: 'monospace' }}
								onChange={e => setDraft(e.target.value)}
							/>
						</>
					)}
					{review && dialog.mode === 'review' && (
						<>
							<p>
								{review.reason} · Proposed by {review.author} at generation {review.base}
							</p>
							<p>Changes compared with the current deployment</p>
							<div style={{ height: 390 }}>
								<Diff
									modelPath={`fleet/${review.id}/${dialog.base}`}
									original={yaml(dialog.original)}
									modified={yaml(review.entries)}
								/>
							</div>
						</>
					)}
					{dialog.mode === 'rollback' && (
						<Alert
							type="warning"
							message="Restore the snapshot immediately preceding this release. This emergency action is audited and takes effect without another approval."
						/>
					)}
					{needsReason && (
						<Input
							aria-label="Reason"
							maxLength={256}
							placeholder="Reason for this change"
							value={reason}
							onChange={e => setReason(e.target.value)}
						/>
					)}
				</Modal>
			)}
		</>
	);
}
