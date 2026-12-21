import { requestJson } from '@/api/base';

export type Kind = 'policies' | 'roles' | 'budgets' | 'access';
export type Session = {
	user: string;
	namespace: string;
	permissions: Partial<Record<Kind, string[]>>;
};
export type Binding = {
	roles: string[];
	subjects: { virtualKey: string; user?: string; keyHash: string }[];
};
export type Budget = {
	scope?: 'Namespace' | 'User';
	limit: { amount: number; unit: 'USD' | 'Tokens' };
	reserve: number;
	window: { timeZone: string; unit: 'Month'; alignment: 'Calendar' };
	onBudgetExceeded: 'Audit' | 'Block';
};
export type Policy = { roleBindingRef: string; role: string; budgetRef?: string };
export type Access = {
	subjects: { kind: string; name: string }[];
	grants: { resource: string; verbs: string[] }[];
};
export type Spec = Policy | Binding | Budget | Access;
export type Resource = {
	name: string;
	resourceVersion: string;
	generation: number;
	managed: boolean;
	spec: Spec;
	status?: { conditions?: { observedGeneration: number; reason: string; status: string }[] };
};

export function getSession() {
	return requestJson<Session>('/api/session');
}
export function listResources(kind: Kind) {
	return requestJson<{ namespace: string; items: Resource[] }>(`/api/${kind}`);
}
export function saveResource(kind: Kind, name: string, version?: string, spec?: Spec) {
	return requestJson(`/api/${kind}/${encodeURIComponent(name)}`, {
		method: !spec ? 'DELETE' : version ? 'PUT' : 'POST',
		headers: { 'X-Requested-With': 'agentgateway', ...(version ? { 'If-Match': version } : {}) },
		body: spec ? JSON.stringify({ spec }) : undefined
	});
}
