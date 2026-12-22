export interface ReferenceRates {
	date: string;
	rates: Record<string, string>;
}
export type Quote = { code: string; date: string; usd: string; local: string };

// ECB publishes both rates per EUR. Divide once and round half up, including
// amounts above the safe integer range in the display currency.
function convert(text: string, from: string, to: string, places: number) {
	const parse = (s: string) => {
		const match = /^(0|[1-9]\d{0,22})(?:\.(\d{1,10}))?$/.exec(s);
		if (!match) return;
		return BigInt(match[1] + (match[2] ?? '').padEnd(10, '0'));
	};
	const amount = parse(text),
		source = parse(from),
		target = parse(to);
	if (amount === undefined || !source || !target) return '';
	const divisor = source * 10n ** 10n;
	const result = (amount * target * 10n ** BigInt(places) + divisor / 2n) / divisor;
	const digits = String(result).padStart(places + 1, '0');
	return places ? `${digits.slice(0, -places)}.${digits.slice(-places)}` : digits;
}

export function toDollars(text: string, quote: Quote) {
	return convert(text, quote.local, quote.usd, 0);
}
export function fromDollars(amount: string, quote: Quote) {
	return convert(amount, quote.usd, quote.local, 2);
}
