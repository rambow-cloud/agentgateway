const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");

async function run() {
	const browser = await chromium.launch();
	try {
		const origin = process.argv[2];
		const page = await browser.newPage({
			ignoreHTTPSErrors: true,
			viewport: { width: 1360, height: 1000 },
		});
		page.setDefaultTimeout(9000);
		const snap = async (name) => {
			if (!process.env.AGW_SCREENSHOTS) return;
			await page.evaluate(() => document.fonts.ready);
			await page.screenshot({
				path: path.join(process.env.AGW_SCREENSHOTS, name + ".png"),
				animations: "disabled",
				fullPage: true,
			});
		};
		const account = (name) =>
			page.getByRole("button", { name: "Account: " + name });
		const login = page.getByText("Sign in with SSO");
		const deepLink = origin + "/ui/inventory/routes?test=1#example";
		await page.goto(deepLink);
		await login.waitFor();
		await snap("login");
		await login.click();
		await expect(account("alice")).toBeVisible();
		await expect(page).toHaveURL(deepLink);
		await account("alice").click();
		const logout = page.getByRole("button", { name: "Sign out" });
		await logout.waitFor();
		await snap("account");
		const cookies = await page.context().cookies(origin);
		await logout.click();
		await expect(page.getByRole("status")).toHaveText("You have signed out.");
		await snap("logout");
		await page.context().addCookies(cookies);
		await page.goto(deepLink);
		await expect(page.getByRole("status")).toHaveText(
			"Your session expired. Sign in again to continue.",
		);
		await snap("expired");
		await login.click();
		await expect(account("bob")).toBeVisible();
		await expect(page).toHaveURL(deepLink);
		await expect(page.getByText("alice")).toHaveCount(0);
		await account("bob").click();
		await logout.click();
		await login.click();
		await expect(page.getByRole("status")).toHaveText(/no access/);
		expect((await page.request.get(origin + "/api/runtime")).status()).toBe(
			401,
		);
		await snap("unmapped");
		await logout.click();
		await expect(page.getByRole("status")).toHaveText("You have signed out.");
		await page.goto(origin + "/callback?error=access_denied");
		await expect(page.getByRole("status")).toHaveText(/cancelled/);
		await snap("cancelled");
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
