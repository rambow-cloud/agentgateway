import { requestJson } from '@/api/base';

export type Dimension = { id: string; expression: string; displayName?: string };
export type Dimensions = { hierarchy: Dimension[]; attributes: Dimension[] };
export type DimensionConfig = {
	source: string;
	editable: boolean;
	ordered?: boolean;
	resourceVersion: string;
	value: Dimensions;
};
const path = '/api/config/dimensions';

export async function getDimensions() {
	const result = await requestJson<DimensionConfig>(path);
	return {
		...result,
		value: { hierarchy: result.value.hierarchy ?? [], attributes: result.value.attributes ?? [] }
	};
}

export function putDimensions(current: DimensionConfig, value: Dimensions, preview: boolean) {
	const query = preview ? '?dryRun=All' : current.ordered ? '' : '?waitForReload=true';
	return requestJson<DimensionConfig>(path + query, {
		method: 'PUT',
		headers: { 'X-Requested-With': 'agentgateway', 'If-Match': current.resourceVersion },
		body: JSON.stringify(value)
	});
}
