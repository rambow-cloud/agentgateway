const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");
async function run() {
	const [off, origin] = process.argv.slice(2);
	const browser = await chromium.launch();
	try {
		const page = await browser.newPage({
			viewport: { width: 1440, height: 900 },
		});
		await page.addInitScript(() => localStorage.setItem("theme", "dark"));
		const errors = [];
		page.on("pageerror", () => errors.push("page error"));
		const snap = async (name) => {
			if (!process.env.AGW_SCREENSHOTS) return;
			await page.mouse.move(0, 0);
			await page.evaluate(() => document.fonts.ready);
			await page.screenshot({
				path: path.join(process.env.AGW_SCREENSHOTS, name + ".png"),
				animations: "disabled",
				fullPage: true,
			});
		};
		const link = page.getByRole("link", { name: "Connectors", exact: true });
		await page.goto(off + "/ui/connectors");
		await expect(page.getByText("Connectors are not enabled")).toBeVisible();
		await expect(link).toHaveCount(0);
		await snap("off");
		const url = origin + "/connectors";
		await page.goto(url);
		await expect(link).toBeVisible();
		await expect(page.getByText("Not authorized", { exact: true })).toHaveCount(
			5,
		);
		await snap("list");
		await page
			.getByRole("row", { name: /Jira/ })
			.getByRole("button")
			.first()
			.click();
		await expect(page.getByText("jira", { exact: true })).toBeVisible();
		await snap("detail");
		const audience =
			"solo-connector://enterpriseagentgateway.solo.io/EnterpriseAgentgatewayBackend/ai-platform/wiki-mcp/search";
		await page.goto(
			url + "?audience=" + encodeURIComponent(audience) + "&status=authorized",
		);
		const selected = page.locator(".connector-selected");
		await expect(selected).toHaveCount(1);
		await expect(selected).toHaveAttribute("data-row-key", audience);
		await expect(selected).toContainText("Not authorized");
		await snap("deeplink");
		const targets = "**/api/connectors/v1/targets";
		await page.route(targets, async (route) => {
			const res = await route.fetch();
			const json = await res.json();
			json[0].grant.status = "authorized";
			await route.fulfill({ json });
		});
		await page.goto(
			url +
				"?audience=" +
				encodeURIComponent(
					audience.replace("wiki-mcp/search", "dev-tools/github"),
				),
		);
		await expect(page.getByRole("row").last()).toContainText(
			"Authorized, expiry unknown",
		);
		await snap("status");
		await page.route(targets, (route) => route.fulfill({ status: 401 }));
		await page.reload();
		await expect(page.getByText("Connector status unavailable")).toBeVisible();
		await expect(page.getByText("Authorized, expiry unknown")).toHaveCount(0);
		await snap("failure");
		await page.unroute(targets);
		await page.getByRole("button", { name: "Retry" }).click();
		await expect(page.getByText("Not authorized", { exact: true })).toHaveCount(
			5,
		);
		expect(errors).toEqual([]);
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
