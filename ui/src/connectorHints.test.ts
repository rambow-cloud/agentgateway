import assert from 'node:assert/strict';
import { test } from 'node:test';

import { connectorAudiences } from '#connectorHints.ts';

const backend = 'ai-platform/dev-tools';
const audience = `solo-connector://enterpriseagentgateway.solo.io/EnterpriseAgentgatewayBackend/${backend}/github`;
const link = `https://ui.example/connectors?audience=${encodeURIComponent(audience)}`;
const hint = `GitHub requires authorization: ${link}`;

test('connector instructions select only the current backend, including multiple targets', () => {
	const text = [hint, hint, 'ordinary instructions', hint.replace('github', 'jira')].join('\r\n');
	assert.deepEqual(
		[...connectorAudiences(text, backend)],
		[audience, audience.replace('github', 'jira')]
	);
	assert.equal(connectorAudiences(hint, 'other/dev-tools').size, 0);
	assert.deepEqual(
		[...connectorAudiences(`Authorize GitHub to continue: ${link}`, backend, true)],
		[audience]
	);
});

test('ignore unexpected or ambiguous grant links', () => {
	for (const value of [
		null,
		{},
		hint + '#secret',
		hint + '&audience=x',
		hint + '&token=x',
		hint + '%2Fx',
		hint.replace('https://', 'https://user@'),
		hint.replace('https:', 'javascript:'),
		hint.replace('/connectors?', '/elicitations?')
	]) {
		assert.equal(connectorAudiences(value, backend).size, 0);
	}
});
