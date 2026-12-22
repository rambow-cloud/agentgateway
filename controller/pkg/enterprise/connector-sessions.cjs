const { chromium, expect } = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");

async function run() {
	const [origin, issuer, audience, grant] = process.argv.slice(2);
	const link = origin + "/connectors?audience=" + encodeURIComponent(audience);
	const browser = await chromium.launch();
	const snapshot = async (page, name) => {
		if (!process.env.AGW_SCREENSHOTS) return;
		await page.evaluate(() => document.fonts.ready);
		await page.screenshot({
			path: path.join(process.env.AGW_SCREENSHOTS, name + ".png"),
			animations: "disabled",
		});
	};
	async function check(page, name, status) {
		await expect(page.getByRole("button", { name: "Account: " + name })).toBeVisible();
		expect(new URL(page.url()).searchParams.get("audience")).toBe(audience);
		const row = page.locator(".connector-selected");
		await expect(row).toHaveAttribute("data-row-key", audience);
		await expect(row).toContainText(status);
		await expect(page.getByRole("button", { name: "Revoke" })).toHaveCount(0);
	}
	async function signIn(user) {
		const page = await browser.newPage({
			ignoreHTTPSErrors: true,
			viewport: { width: 1440, height: 900 },
			colorScheme: "dark",
		});
		page.setDefaultTimeout(9000);
		await page.goto(link);
		await page.getByText("Sign in with SSO").click();
		await check(page, user, "Authorized, expiry unknown");
		await snapshot(page, user + "-before");
		return page;
	}
	try {
		const alice = await signIn("alice");
		// Switch only the test IdP account. Keep Alice's UI session active.
		await alice.request.get(issuer + "/end?post_logout_redirect_uri=/", { maxRedirects: 0 });
		const bob = await signIn("bob");
		const revoke = async (page, token) => (await page.request.delete(
			origin + "/api/connectors/v1/grants/" + grant,
			{ headers: token ? { Authorization: "Bearer " + token } : {} },
		)).status();
		expect(await revoke(alice)).toBe(401);
		expect(await revoke(bob, process.env.BOB_FIXTURE)).toBe(403);
		await alice.reload();
		await check(alice, "alice", "Authorized, expiry unknown");
		for (let i = 0; i < 2; i++)
			expect(await revoke(alice, process.env.ALICE_FIXTURE)).toBe(204);
		await Promise.all([alice.reload(), bob.reload()]);
		await check(alice, "alice", "Not authorized");
		await check(bob, "bob", "Authorized, expiry unknown");
		await snapshot(alice, "alice-after");
		await snapshot(bob, "bob-after");
	} finally {
		await browser.close();
	}
}
run().catch((err) => {
	console.error(err);
	process.exitCode = 1;
});
