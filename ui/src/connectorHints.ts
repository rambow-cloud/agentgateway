// Extract only the audience. Never use a URL or display name from an MCP
// server as a navigation target or as proof of an authorized connection.
export function connectorAudiences(instructions: unknown, backend: string, tool = false) {
	const audiences = new Set<string>();
	if (typeof instructions !== 'string' || instructions.length > 65536) return audiences;
	const pattern = tool
		? /^Authorize .+ to continue: (https?:\/\/\S+)$/
		: /^.+ requires authorization: (https?:\/\/\S+)$/;
	const prefix = `solo-connector://enterpriseagentgateway.solo.io/EnterpriseAgentgatewayBackend/${backend}/`;
	for (const line of instructions.split(/\r?\n/)) {
		const link = line.match(pattern)?.[1];
		if (!link || !URL.canParse(link)) continue;
		const url = new URL(link);
		const audience = url.searchParams.get('audience');
		if (
			url.pathname !== '/connectors' ||
			url.username ||
			url.password ||
			url.hash ||
			url.searchParams.size !== 1 ||
			!audience?.startsWith(prefix)
		)
			continue;
		if (/^[a-zA-Z0-9_.-]+$/.test(audience.slice(prefix.length))) audiences.add(audience);
	}
	return audiences;
}
