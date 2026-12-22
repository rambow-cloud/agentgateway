import { DatePicker } from 'antd';

import '@/components/TraceExplorer.css';

const minutes = {
	'1m': 1,
	'5m': 5,
	'15m': 15,
	'30m': 30,
	'1h': 60,
	'6h': 360,
	'24h': 1440,
	'7d': 10080,
	'30d': 43200
};
export type Range = keyof typeof minutes | { from: string; to: string };
export function windowFor(range: Range) {
	if (typeof range !== 'string') return range;
	const end = Date.now();
	return {
		from: new Date(end - minutes[range] * 60000).toISOString(),
		to: new Date(end).toISOString()
	};
}
export function TracePeriod({ range, setRange }: { range: Range; setRange: (r: Range) => void }) {
	return (
		<>
			<div className="trace-periods">
				{(Object.keys(minutes) as (keyof typeof minutes)[]).map(k => (
					<button key={k} type="button" aria-pressed={k === range} onClick={() => setRange(k)}>
						{k}
					</button>
				))}
				<button
					type="button"
					aria-pressed={typeof range === 'object'}
					onClick={() => setRange(windowFor(range))}
				>
					Custom
				</button>
			</div>
			{typeof range === 'object' && (
				<DatePicker.RangePicker
					showTime
					allowClear={false}
					onChange={dates => {
						if (dates?.[0] && dates[1])
							setRange({ from: dates[0].toISOString(), to: dates[1].toISOString() });
					}}
				/>
			)}
		</>
	);
}
