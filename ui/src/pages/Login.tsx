import { Button } from 'antd';
import { useEffect } from 'react';

import { apiBase } from '@/api/base';
import logoDark from '@/assets/agw-dark.svg';
import logoLight from '@/assets/agw-light.svg';
import { withBasePath } from '@/uiBase';

const messages = new Map([
	['failed', 'Sign-in failed or was cancelled. Please try again.'],
	['expired', 'Your session expired. Sign in again to continue.'],
	['denied', 'Your account has no access. Sign out to use a different account.'],
	['logout', 'You have signed out.']
]);

export function LoginPage() {
	const params = new URLSearchParams(window.location.search);
	const status = params.get('status') ?? '';
	const message = messages.get(status);
	const rawReturnTo = params.get('returnTo') ?? '';
	const safeReturnTo =
		rawReturnTo.startsWith('/') && !rawReturnTo.startsWith('//') && !rawReturnTo.includes('\\')
			? rawReturnTo
			: '/ui';
	const returnTo = withBasePath(safeReturnTo, apiBase);
	const query = new URLSearchParams({ returnTo });

	useEffect(() => {
		document.title = 'Sign in · Agentgateway';
		document.documentElement.dataset.theme =
			localStorage.getItem('theme') ??
			(window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');
	}, []);

	return (
		<main className="login-page">
			<section className="login-card" aria-labelledby="login-heading">
				<div className="login-brand">
					<img className="brand-logo brand-logo-light" src={logoLight} alt="agentgateway" />
					<img className="brand-logo brand-logo-dark" src={logoDark} alt="agentgateway" />
				</div>
				<h1 id="login-heading">Sign in</h1>
				<p role="status">
					{message ?? 'Sign in with your organization’s identity provider to continue.'}
				</p>
				{status === 'denied' ? (
					<form method="post" action={`${apiBase}/api/auth/logout`}>
						<Button type="primary" size="large" block htmlType="submit">
							Sign out
						</Button>
					</form>
				) : (
					<Button type="primary" size="large" block href={`${apiBase}/api/auth/login?${query}`}>
						Sign in with SSO
					</Button>
				)}
			</section>
		</main>
	);
}
