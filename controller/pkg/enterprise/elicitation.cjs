const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");
async function run() {
	const browser = await chromium.launch();
	try {
		const page = await browser.newPage({
			viewport: { width: 1440, height: 900 },
		});
		await page.addInitScript(() => localStorage.setItem("theme", "dark"));
		const origin = process.argv[2];
		await page.goto(origin + "/ui/llm/playground");
		await page.getByRole("button", { name: /github-interactive.*MCP/ }).click();
		await page
			.getByPlaceholder("Enter route token if required")
			.fill("user-one");
		const connect = page.getByRole("button", { name: "Connect", exact: true });
		const methods = [];
		page.on("request", (r) => {
			if (new URL(r.url()).pathname === "/api/playground/mcp")
				methods.push(r.postDataJSON().method);
		});
		await connect.click();
		await expect(
			page.getByText(/Authorization required. This console cannot complete/),
		).toBeVisible();
		await expect(page.locator("body")).not.toContainText(
			/localhost:8090|private/,
		);
		expect(new URL(page.url()).origin).toEqual(origin);
		const snap = async (name) => {
			if (!process.env.AGW_SCREENSHOTS) return;
			await page.evaluate(() => document.fonts.ready);
			await page.mouse.move(0, 0);
			await page.screenshot({
				path: path.join(process.env.AGW_SCREENSHOTS, name + ".png"),
				animations: "disabled",
				fullPage: true,
			});
		};
		await snap("challenge");
		expect(methods).toEqual(["initialize"]);
		// The fixture now simulates approval outside the Playground.
		await connect.click();
		await page.getByRole("button", { name: /get_me/ }).click();
		await expect(page.getByText(/Authorization required/)).toHaveCount(0);
		await page.getByRole("button", { name: "Run Tool" }).click();
		await expect(page.locator(".managed-tools pre")).toContainText("sample-user");
		expect(methods).toEqual([
			"initialize", "initialize", "notifications/initialized", "tools/list", "tools/call",
		]);
		await snap("retry");
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
