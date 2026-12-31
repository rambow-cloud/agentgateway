import { requestJson } from '@/api/base';

export interface QuotaTimelineEvent {
	action: string;
	actor: string;
	at: string;
	note?: string;
}

export interface QuotaRequestRecord {
	id: string;
	idempotencyKey: string;
	organization: string;
	workspace: string;
	applicant: string;
	targetUid?: string;
	budgetName: string;
	entryName: string;
	subject: string;
	unit: 'USD' | 'Tokens';
	windowLabel?: string;
	baseLimit: string;
	deltaAmount: string;
	resourceVersion?: string;
	durationHours: number;
	reason: string;
	status: 'pending' | 'withdrawn' | 'approved' | 'rejected' | 'expired';
	approver?: string;
	decisionReason?: string;
	decidedAt?: string;
	extensionId?: string;
	version: number;
	createdAt: string;
	updatedAt: string;
	timeline: QuotaTimelineEvent[];
}

export interface QuotaExtensionRecord {
	id: string;
	approvalId: string;
	requestId: string;
	organization: string;
	workspace: string;
	budgetName: string;
	entryName: string;
	subject: string;
	unit: 'USD' | 'Tokens';
	baseLimit: string;
	deltaAmount: string;
	effectiveFrom: string;
	expiresAt: string;
	revokedAt?: string;
	revokedBy?: string;
	revokeReason?: string;
	createdAt: string;
}

export interface QuotaStateResponse {
	actor: string;
	canApprove: boolean;
	mine: QuotaRequestRecord[];
	inbox: QuotaRequestRecord[];
	extensions: QuotaExtensionRecord[];
}

export interface SubmitQuotaInput {
	idempotencyKey: string;
	organization: string;
	workspace: string;
	budgetName: string;
	entryName: string;
	subject?: string;
	unit: 'USD' | 'Tokens';
	baseLimit: string;
	deltaAmount: string;
	durationHours: number;
	reason: string;
}

const HEADERS = { 'X-Requested-With': 'agentgateway' };

export function listQuotaState(signal?: AbortSignal) {
	return requestJson<QuotaStateResponse>('/api/costs/quota-requests', { signal });
}

export function submitQuotaRequest(input: SubmitQuotaInput) {
	return requestJson<QuotaRequestRecord>('/api/costs/quota-requests', {
		method: 'POST',
		headers: HEADERS,
		body: JSON.stringify(input)
	});
}

export function withdrawQuotaRequest(id: string) {
	return requestJson<QuotaRequestRecord>(
		`/api/costs/quota-requests/${encodeURIComponent(id)}/withdraw`,
		{
			method: 'POST',
			headers: HEADERS,
			body: '{}'
		}
	);
}

export function decideQuotaRequest(
	id: string,
	payload: { decision: 'approve' | 'reject'; reason: string; version: number }
) {
	return requestJson<{ request: QuotaRequestRecord; extension?: QuotaExtensionRecord }>(
		`/api/costs/quota-requests/${encodeURIComponent(id)}/decide`,
		{
			method: 'POST',
			headers: HEADERS,
			body: JSON.stringify(payload)
		}
	);
}

export function revokeQuotaExtension(id: string, reason: string) {
	return requestJson<QuotaExtensionRecord>(
		`/api/costs/quota-extensions/${encodeURIComponent(id)}/revoke`,
		{
			method: 'POST',
			headers: HEADERS,
			body: JSON.stringify({ reason })
		}
	);
}
