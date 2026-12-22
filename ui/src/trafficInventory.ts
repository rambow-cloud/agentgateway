import type { LocalGateway, LocalGatewayListener } from '@/gateway-config';

export function localListeners(name: string, gateway: LocalGateway) {
	const listeners: LocalGatewayListener[] = gateway.listeners?.length
		? gateway.listeners
		: [{ name, protocol: gateway.protocol, tls: gateway.tls }];
	return listeners.map((l, i) => ({
		name: l.name ?? `listener${i}`,
		hostname: l.hostname ?? undefined,
		port: gateway.port ?? undefined,
		protocol: l.protocol ?? (l.tls ? 'HTTPS' : 'HTTP'),
		conditions: undefined
	}));
}

export function localGateways(refs?: string | string[]) {
	return refs?.length ? [refs].flat() : ['default'];
}
