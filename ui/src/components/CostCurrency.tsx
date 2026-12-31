import { useQuery } from '@tanstack/react-query';
import { Select } from 'antd';
import { createContext, useContext, useEffect, useState } from 'react';

import { requestJson } from '@/api/base';
import { type BudgetEntry, budgetLimit } from '@/budgetRows';
import { fromDollars, type Quote, type ReferenceRates } from '@/currency';

function quoteFor(table: ReferenceRates | undefined, code: string): Quote | undefined {
	if (!table || code === 'USD' || !table.rates[code] || !table.rates.USD) return;
	return { code, date: table.date, usd: table.rates.USD, local: table.rates[code] };
}

export const CurrencyContext = createContext<Quote | undefined>(undefined);
export function CostCurrency({ select }: { select: (quote: Quote | undefined) => void }) {
	const [opened, setOpened] = useState(false);
	const query = useQuery({
		queryKey: ['referenceRates'],
		queryFn: () => requestJson<ReferenceRates>('/api/costs/reference-rates'),
		enabled: opened,
		retry: false,
		staleTime: 0,
		refetchOnWindowFocus: false
	});
	const quote = useContext(CurrencyContext);
	const table = query.isError || query.isFetching ? undefined : query.data;
	useEffect(() => {
		if (!quote) return;
		if (table) {
			const latest = quoteFor(table, quote.code);
			if (
				!latest ||
				latest.date !== quote.date ||
				latest.local !== quote.local ||
				latest.usd !== quote.usd
			) {
				select(latest);
				return;
			}
		}
		// Drop the display currency on failed refresh or expiry. The draft is in USD.
		const remaining = Date.parse(quote.date) + 7 * 86400000 - Date.now();
		if (query.isError || !(remaining > 0)) {
			select(undefined);
			return;
		}
		const delay = Math.min(remaining, 2147483647);
		const timer = setTimeout(() => select(undefined), delay);
		return () => clearTimeout(timer);
	}, [quote, table, query.isError, select]);
	return (
		<>
			{query.isError && (
				<span className="budget-muted" role="status">
					Rates unavailable. Use USD.
				</span>
			)}
			{quote && <span className="budget-muted">ECB · {quote.date}</span>}
			<Select
				aria-label="Display currency"
				style={{ width: 102 }}
				value={quote?.code ?? 'USD'}
				loading={query.isFetching}
				options={Object.keys(table?.rates ?? { USD: '1' })
					.sort()
					.map(value => ({ value }))}
				onOpenChange={setOpened}
				onChange={code => select(quoteFor(table, code))}
			/>
		</>
	);
}

export function DisplayLimit({ entry }: { entry: BudgetEntry }) {
	const quote = useContext(CurrencyContext);
	const usd = budgetLimit(entry);
	if (!quote || entry.limit.unit === 'Tokens') return usd;
	const value = fromDollars(entry.limit.amount, quote);
	return value ? (
		<span title={usd}>
			{quote.code} {value}
		</span>
	) : (
		usd
	);
}
