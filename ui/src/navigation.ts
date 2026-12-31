import type { RuntimeInfo } from '@/api/runtimeApi';

type UI = RuntimeInfo['ui'];

export function canConfigure(ui: UI) {
	return (
		ui.gatewayMode === 'standalone' &&
		!ui.fleet &&
		(ui.configStoreMode === 'hybrid' || !ui.fileReadOnly) &&
		ui.features?.configuration !== false &&
		!ui.configReadOnly &&
		ui.configStoreMode !== 'readOnly'
	);
}

export function showCosts(ui: UI) {
	const grants = ui.governance?.permissions;
	return (
		ui.features?.costManagement !== false &&
		(!grants || !!grants.budgets || !!grants['llm.budget'] || ui.features?.catalog === true)
	);
}

export function showKeys(ui: UI) {
	const policy = ui.features?.keyAccess;
	return (
		ui.features?.costManagement !== false &&
		(!policy || policy.viewGlobal || policy.viewLlm) &&
		(!ui.governance || !!ui.governance.permissions.virtualKeys)
	);
}
