import { importSpec, maxSpecBytes } from '@/composable';

async function fetchSpec(url: string, signal: AbortSignal) {
	const target = new URL(url);
	if (
		(target.protocol !== 'https:' && target.origin !== self.location.origin) ||
		target.username ||
		target.password
	)
		throw Error('Use a same-origin or HTTPS URL without credentials.');
	const response = await fetch(target, {
		credentials: 'omit',
		redirect: 'error',
		referrerPolicy: 'no-referrer',
		signal
	});
	if (!response.ok || !response.body) throw Error('Cannot load OpenAPI document.');
	const reader = response.body.getReader();
	const decoder = new TextDecoder('utf-8', { fatal: true });
	let result = '',
		size = 0;
	for (;;) {
		const { done, value } = await reader.read();
		if (done) return result + decoder.decode();
		size += value.length;
		if (size > maxSpecBytes) {
			await reader.cancel();
			throw Error('OpenAPI files must be at most 5 MiB.');
		}
		result += decoder.decode(value, { stream: true });
	}
}

self.onmessage = async ({ data }: { data: { source: string | File | null; url: string } }) => {
	try {
		const { source, url } = data;
		let raw: string;
		if (source === null) raw = await fetchSpec(url, AbortSignal.timeout(15000));
		else if (typeof source === 'string') raw = source;
		else {
			if (!/\.(ya?ml|json)$/i.test(source.name) || source.size > maxSpecBytes)
				throw Error('Use a YAML or JSON file up to 5 MiB.');
			raw = await source.text();
		}
		self.postMessage({ raw, draft: importSpec(raw, source instanceof File ? source.name : '') });
	} catch (error) {
		self.postMessage({
			error: error instanceof Error ? error.message : 'Could not import document.'
		});
	}
};
