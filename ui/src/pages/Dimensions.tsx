import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Button, Input, Modal } from 'antd';
import { ArrowDown, ArrowUp, ChevronDown, Network, Plus, Tag, Trash2 } from 'lucide-react';
import { useState } from 'react';

import { ApiError } from '@/api/base';
import {
	type Dimension,
	type DimensionConfig,
	type Dimensions,
	getDimensions,
	putDimensions
} from '@/api/dimensionsApi';
import { entries, scope } from '@/budgetRows';
import { lazyEditor } from '@/components/lazyEditor';
import { Field, PageHeader, StatusBanner } from '@/components/Primitives';
import { invalidateConfigViews, useConfigResourcesByKind, useRuntimeInfo } from '@/hooks';
import { toYamlText } from '@/policies/policyUtils';
import '@/pages/Dimensions.css';

const Diff = lazyEditor(() =>
	import('@/components/ConfigDiffMonaco').then(module => module.ConfigDiffMonaco)
);

export function DimensionsPage() {
	const runtime = useRuntimeInfo({ watchAccess: true }).data;
	const enabled = !!runtime?.ui.features?.dimensions;
	const key = JSON.stringify([
		runtime?.user?.subject,
		runtime?.ui.governance,
		runtime?.ui.fileReadOnly,
		runtime?.ui.features?.costManagementWrites
	]);
	const query = useQuery({
		queryKey: ['dimensions', key],
		queryFn: getDimensions,
		enabled,
		gcTime: 0,
		retry: false,
		refetchOnWindowFocus: 'always'
	});
	if (!runtime || query.isLoading)
		return <StatusBanner state="loading" title="Loading dimensions" />;
	if (!enabled || (query.error instanceof ApiError && query.error.status === 403))
		return (
			<StatusBanner state="info" title="Access unavailable">
				You do not have permission to view dimensions.
			</StatusBanner>
		);
	if (query.error || !query.data)
		return (
			<StatusBanner
				state="bad"
				title="Could not load dimensions"
				action={<Button onClick={() => void query.refetch()}>Retry</Button>}
			>
				{query.error?.message}
			</StatusBanner>
		);
	return <Editor key={key} current={query.data} reload={() => query.refetch()} />;
}

// Use the same authorized projection as the Budgets page. The server checks
// the full set of dependencies without revealing hidden names or subjects.
function References({ removed }: { removed: string[] }) {
	const enabled = useRuntimeInfo().data?.ui.features?.costManagement !== false;
	const budgets = useConfigResourcesByKind('llm.budget', { enabled, watch: true });
	if (!enabled || budgets.forbidden || budgets.error)
		return <StatusBanner state="warn" title="Budget references unavailable" />;
	if (!budgets.data || budgets.isFetching)
		return <StatusBanner state="loading" title="Checking budget references" />;
	const refs = budgets.data.resources.flatMap(row =>
		entries(row).flatMap(entry => {
			const ids = removed.filter(id => Object.hasOwn(entry.subject ?? {}, id));
			if (!ids.length) return [];
			const name = row.id === entry.name ? row.id : `${row.id} / ${entry.name}`;
			return [`${scope(row)} · ${name} · ${ids.join(', ')}`];
		})
	);
	return (
		<StatusBanner
			state="warn"
			title={
				budgets.data.partial
					? 'Budget reference check incomplete'
					: refs.length
						? 'Referenced by visible budgets'
						: 'No visible budget references'
			}
		>
			{refs.length > 0 && (
				<ul>
					{refs.map(ref => (
						<li key={ref}>{ref}</li>
					))}
				</ul>
			)}
			Only budgets you can view are shown. Other references may prevent removal.
		</StatusBanner>
	);
}

function Editor({ current, reload }: { current: DimensionConfig; reload: () => Promise<unknown> }) {
	const client = useQueryClient();
	const [draft, setDraft] = useState<DimensionConfig>();
	const [open, setOpen] = useState('');
	const [preview, setPreview] = useState(false);
	const config = draft ?? current;
	const { value, ordered } = config;
	const editable = current.editable && config.editable;
	const stale = current.resourceVersion !== config.resourceVersion;
	const all = [...value.hierarchy, ...value.attributes];
	const ids = new Set(all.map(d => d.id));
	const removed = draft
		? [...current.value.hierarchy, ...current.value.attributes]
				.map(d => d.id)
				.filter(id => !ids.has(id))
		: [];
	const invalid = all.some(d => !d.id.trim() || d.id !== d.id.trim() || !d.expression.trim())
		? 'Enter an identifier without surrounding spaces and a CEL expression.'
		: all.some(d => ['model', 'provider'].includes(d.id))
			? 'Model and provider are reserved dimensions.'
			: ids.size !== all.length
				? 'Use each identifier only once across scopes and attributes.'
				: '';
	const save = useMutation({
		mutationFn: (dryRun: boolean) => putDimensions(config, value, dryRun),
		onSuccess: async (_, dryRun) => {
			if (dryRun) {
				setPreview(true);
				return;
			}
			setPreview(false);
			await reload();
			setDraft(undefined);
			setOpen('');
		},
		onError: () => setPreview(false),
		onSettled: (_result, _error, dryRun) => {
			if (dryRun || ordered) return;
			// A failed reload can still mean persistence succeeded. Whole-file
			// editors read cached values directly, even when marked stale.
			client.removeQueries({ queryKey: ['config'] });
			client.removeQueries({ queryKey: ['rawConfigText'] });
			return invalidateConfigViews(client);
		}
	});
	const conflict = stale || (save.error instanceof ApiError && save.error.status === 412);
	const reset = async () => {
		await reload();
		setDraft(undefined);
		setOpen('');
		save.reset();
	};
	function section(key: keyof Dimensions, title: string, hint: string) {
		const scopes = key === 'hierarchy';
		const fixed = scopes && !ordered;
		const Icon = scopes ? Network : Tag;
		const rows = value[key];
		const update = (items: Dimension[]) => {
			setDraft({ ...config, value: { ...value, [key]: items } });
			setPreview(false);
			save.reset();
		};
		return (
			<section className="dimension-section">
				<header>
					<div>
						<h2>{title}</h2>
						<p>{hint}</p>
					</div>
					{editable && !fixed && (
						<Button
							shape="round"
							icon={<Plus size={16} />}
							onClick={() => {
								update([...rows, { id: '', expression: '' }]);
								setOpen(key + rows.length);
							}}
						>
							Add {scopes ? 'scope' : 'attribute'}
						</Button>
					)}
				</header>
				{!scopes && <p>Model and Provider are built-in dimensions and cannot be modified.</p>}
				{rows.map((row, i) => {
					const name = key + i;
					const expanded = open === name;
					const label = row.displayName || row.id || `New ${scopes ? 'scope' : 'attribute'}`;
					const edit = (patch: Partial<Dimension>) =>
						update(rows.map((d, index) => (i === index ? { ...d, ...patch } : d)));
					const move = (by: number) => {
						const next = rows.slice();
						next.splice(i, 1);
						next.splice(i + by, 0, row);
						update(next);
						setOpen(expanded ? key + (i + by) : '');
					};
					return (
						<article key={name}>
							<div className="dimension-summary">
								<button
									type="button"
									aria-expanded={expanded}
									onClick={() => setOpen(expanded ? '' : name)}
								>
									<Icon size={34} />
									<span>
										<strong>{label}</strong>
										{row.displayName && <small>{row.id}</small>}
									</span>
								</button>
								{editable && !fixed && (
									<>
										{scopes &&
											[-1, 1].map(n => (
												<Button
													key={n}
													shape="circle"
													aria-label={`Move ${label} ${n < 0 ? 'up' : 'down'}`}
													disabled={!rows[i + n]}
													icon={n < 0 ? <ArrowUp size={14} /> : <ArrowDown size={14} />}
													onClick={() => move(n)}
												/>
											))}
										<Button
											danger
											shape="circle"
											aria-label={`Remove ${label}`}
											icon={<Trash2 size={15} />}
											onClick={() => {
												update(rows.filter((_, j) => i !== j));
												setOpen('');
											}}
										/>
									</>
								)}
								<Button
									type="text"
									aria-label={`${expanded ? 'Collapse' : 'Expand'} ${label}`}
									icon={
										<ChevronDown
											size={20}
											style={{ transform: expanded ? 'rotate(180deg)' : undefined }}
										/>
									}
									onClick={() => setOpen(expanded ? '' : name)}
								/>
							</div>
							{expanded && (
								<div className="dimension-fields">
									<Field label="Identifier">
										<Input
											value={row.id}
											readOnly={!editable || fixed}
											onChange={e => edit({ id: e.target.value })}
										/>
									</Field>
									{ordered && (
										<Field label="Display name">
											<Input
												value={row.displayName}
												readOnly={!editable}
												onChange={e => edit({ displayName: e.target.value })}
											/>
										</Field>
									)}
									<Field label="CEL expression">
										<Input.TextArea
											autoSize={{ minRows: 2 }}
											readOnly={!editable}
											value={row.expression}
											onChange={e => edit({ expression: e.target.value })}
										/>
									</Field>
								</div>
							)}
						</article>
					);
				})}
			</section>
		);
	}
	return (
		<div className="page-stack dimension-page">
			<h1>
				<Network size={16} /> Dimensions
			</h1>
			<PageHeader
				title="Scopes & Attributes"
				description={current.source}
				actions={
					editable ? (
						<div className="button-row">
							{draft && (
								<Button disabled={save.isPending} onClick={() => void reset()}>
									Discard changes
								</Button>
							)}
							<Button
								type="primary"
								shape="round"
								disabled={!draft || !!invalid || conflict}
								loading={save.isPending && !preview}
								onClick={() => save.mutate(true)}
							>
								Save Changes
							</Button>
						</div>
					) : undefined
				}
			/>
			{!editable && <StatusBanner state="info" title="Read-only dimensions" />}
			{conflict ? (
				<StatusBanner
					state="warn"
					title="Dimensions changed"
					action={<Button onClick={() => void reset()}>Reload</Button>}
				>
					Reload to discard your edits and view the latest configuration.
				</StatusBanner>
			) : (
				save.error && (
					<StatusBanner state="bad" title="Could not save dimensions">
						{save.error.message}
					</StatusBanner>
				)
			)}
			{draft && invalid && (
				<StatusBanner state="warn" title="Check dimension fields">
					{invalid}
				</StatusBanner>
			)}
			{editable && !conflict && removed.length > 0 && <References removed={removed} />}
			<fieldset disabled={save.isPending}>
				{section(
					'hierarchy',
					'Scopes',
					ordered
						? 'Ordered hierarchy for budget subjects.'
						: 'Built-in identity attributes for budget subjects.'
				)}
				{section(
					'attributes',
					'Custom Attributes',
					'Flat attributes for filters and budget subjects.'
				)}
			</fieldset>
			<Modal
				open={preview && editable && !conflict}
				destroyOnHidden
				title="Review dimension changes"
				okText="Apply changes"
				confirmLoading={save.isPending}
				onOk={() => save.mutate(false)}
				onCancel={() => setPreview(false)}
				width={880}
			>
				<div style={{ height: 380 }}>
					<Diff
						modelPath="dimensions.yaml"
						original={toYamlText(current.value)}
						modified={toYamlText(value)}
					/>
				</div>
			</Modal>
		</div>
	);
}
