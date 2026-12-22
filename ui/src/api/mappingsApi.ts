import { requestJson } from '@/api/base';

type Workspace = { organization: string; id: string; name: string };
type Assignment = {
	organization: string;
	workspace: string;
	dimension: string;
	subject: string | null;
	until: number | null;
	version: number;
	resolved: boolean;
};
export type Resource = {
	uid: string;
	name: string;
	namespace: string;
	dimensions: string[];
	available: boolean;
	conflict: boolean;
	assignment: Assignment | null;
};
export type Inventory = {
	actor: string;
	cluster: string;
	workspaces: Workspace[];
	resources: Resource[];
	editable: boolean;
};
export type Change = Pick<Inventory, 'actor' | 'cluster'> & {
	uids: string[];
	organization: string;
	workspace: string;
	dimension: string | null;
	subject: string | null;
	until: number | null;
	release: boolean;
};
export type Preview = Omit<Change, 'actor' | 'uids' | 'release'> & {
	conflict: boolean;
	changes: Array<{
		resource?: Pick<Resource, 'name' | 'namespace' | 'uid'>;
		uid?: string;
		conflict?: boolean;
		before: Pick<Assignment, 'dimension' | 'subject' | 'until'> | null;
		version: number;
	}>;
};

const path = '/api/config/access/mappings';
export async function getMappings(actor: string) {
	const data = await requestJson<Inventory>(path);
	if (data.actor !== actor) throw new Error('Account changed. Refresh to continue.');
	return data;
}
export function changeMappings(change: Change, confirmed?: Preview) {
	return requestJson<Preview>(path, {
		method: 'POST',
		headers: { 'X-Requested-With': 'agentgateway' },
		body: JSON.stringify({ ...change, confirmed })
	});
}
