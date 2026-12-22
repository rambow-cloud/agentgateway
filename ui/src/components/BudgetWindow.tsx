import { useQuery } from '@tanstack/react-query';

import { ApiError, requestJson } from '@/api/base';
import type { BudgetEntry } from '@/budgetRows';

type Bounds = { start: number; end: number | null; timeZone: string };
function format(ms: number) {
	return new Date(ms)
		.toISOString()
		.replace('T', ' ')
		.replace(/(:00)?\.000Z$/, ' UTC');
}

export function BudgetWindow({
	window,
	editing = false
}: {
	window: BudgetEntry['window'];
	editing?: boolean;
}) {
	const query = useQuery({
		queryKey: ['budget-window', window],
		enabled: !!window,
		queryFn: ({ signal }) => {
			const params = new URLSearchParams();
			for (const [key, value] of Object.entries(window ?? {}))
				if (value !== undefined) params.set(key, value);
			return requestJson<Bounds>('/api/config/budget-window?' + params, { signal });
		},
		retry: false,
		refetchInterval: q =>
			q.state.data?.end ? Math.max(1000, Math.min(q.state.data.end - Date.now(), 60000)) : false
	});
	if (!window) return <span className="budget-muted">Never resets</span>;
	if (query.error)
		return (
			<span className="budget-muted">
				{query.error instanceof ApiError && query.error.status === 400
					? 'Invalid reset window.'
					: 'Reset preview unavailable.'}
			</span>
		);
	const bounds = query.data;
	if (!bounds?.end) return null;
	return (
		<span className="budget-muted">
			{window.timeZone && window.timeZone !== bounds.timeZone && 'Unknown time zone. Using UTC. '}
			{editing && <>Starts {format(bounds.start)} · </>}
			Resets <time dateTime={new Date(bounds.end).toISOString()}>{format(bounds.end)}</time>
			{editing && window.alignment === 'Calendar' && ' · Calendar windows require PostgreSQL.'}
		</span>
	);
}
