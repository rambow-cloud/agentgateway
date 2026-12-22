import { requestJson } from '@/api/base';
import { requestConfigWrite } from '@/api/configApi';

export interface User {
	id: string;
	name: string;
}
export interface Organization extends User {
	allowedModels: string[];
	admins: string[];
	provisioner?: string;
	members: string[];
}
export interface Workspace extends User {
	organization: string;
	allowedModels: string[];
}
export interface Place {
	organization: string;
	workspace: string;
}
export interface Scope extends Place {
	user: string;
}
export type Role = 'workspaceAdmin' | 'developer' | 'viewer';
export interface AccessRequest {
	id: string;
	invitation: boolean;
	creator: string | null;
	binding: Binding;
	hours: number | null;
	deadline: number;
}
export interface Binding {
	expiresAt?: number;
	scope: Scope;
	role: Role;
	allowedModels: string[];
}
export interface Group extends User {
	organization: string;
	kind: 'group' | 'department';
	parent?: string | null;
	members: string[];
	grants: (Omit<Binding, 'scope'> & { workspace: string })[];
}
export interface Exit {
	user: string;
	idp: boolean;
	kubernetes: boolean;
	policies: boolean;
}
export interface ArchivedScope {
	organization: string;
	workspace: string | null;
	name: string;
	archivedAt: number;
}
export interface Directory {
	sync?: {
		organization: string;
		batch: number;
		total: number;
		received: number;
		full: boolean;
		stale: boolean;
		last: { batch: number; changed: number; completedAt: number } | null;
		changes: {
			userName: string;
			displayName: string;
			active: boolean;
			action: string;
			reason: string | null;
		}[];
	}[];
	archived?: ArchivedScope[];
	reviews?: { binding: Binding; reviewer: string | null; reviewedAt: number }[];
	exclusions?: Scope[];
	exits?: Exit[];
	principal: { subject: string | null; platformAdmin: boolean };
	generation: number;
	users: (User & { suspended?: boolean; protectedAdmin?: boolean })[];
	organizations: Organization[];
	workspaces: Workspace[];
	bindings: Binding[];
	directBindings?: Binding[];
	inherited?: Scope[];
	groups?: Group[];
	pending?: AccessRequest[];
	provisioned?: { organization: string; id: string; subject: string | null }[];
	keys: { id: string; name: string; scope: Scope; revoke?: boolean; activity?: boolean }[];
	permissions: {
		manageOrganizations: boolean;
		manageWorkspaces: string[];
		manageMembers: Place[];
		editBindings: Scope[];
		issueKeys: Scope[];
	};
}

export type Change =
	| { action: 'applySync'; organization: string; batch: number }
	| { action: 'reviewAccess'; scope: Scope; keep: boolean }
	| { action: 'restoreInheritance'; scope: Scope }
	| { action: 'confirmExit'; value: Exit }
	| { action: 'proposeAccess'; binding: Binding; invitation: boolean; hours?: number }
	| { action: 'decideAccess'; id: string; accept: boolean }
	| { action: 'saveGroup'; value: Group }
	| { action: 'removeGroup'; organization: string; id: string }
	| { action: 'saveUser'; value: User }
	| {
			action: 'onboard';
			users: User[];
			organization: string;
			workspace: string;
			role: Role;
			allowedModels: string[];
	  }
	| { action: 'suspendUser' | 'resumeUser' | 'offboardUser'; id: string }
	| { action: 'saveOrganization'; value: Organization }
	| { action: 'saveWorkspace'; value: Workspace }
	| { action: 'saveBinding'; value: Binding }
	| { action: 'removeUser' | 'removeOrganization' | 'revokeKey'; id: string }
	| { action: 'removeWorkspace'; organization: string; id: string }
	| { action: 'removeBinding'; scope: Scope }
	| { action: 'issueKey'; scope: Scope; name: string };

const endpoint = '/api/config/access';
export function getDirectory() {
	return requestJson<Directory>(endpoint);
}

export function changeDirectory(change: Change, generation: number, subject: string | null) {
	return requestConfigWrite<{ generation: number; key: string | null }>(endpoint, {
		method: 'PUT',
		headers: {
			'If-Match': String(generation),
			'X-Requested-With': 'agentgateway',
			'X-Agentgateway-Expected-Subject': encodeURIComponent(JSON.stringify(subject))
		},
		body: JSON.stringify(change)
	});
}

interface KeyActivity {
	logs?: Array<{
		id: string;
		completedAt: string;
		model: string | null;
		status: number | null;
		usage: { totalTokens: number | null };
		cost: number | null;
	}> | null;
	budgets?: Array<{
		name: string;
		limit: { unit: string; amount: string };
		usage: { used: string; remaining: string; exceeded: boolean };
		onBudgetExceeded: string;
	}>;
}

export function getKeyActivity(id: string) {
	return requestJson<KeyActivity>(`${endpoint}/activity?keyId=${encodeURIComponent(id)}`);
}
