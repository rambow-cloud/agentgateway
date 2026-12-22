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
		await page.getByRole("button", { name: "Connect", exact: true }).click();
		await expect(
			page.getByText(/Authorization required. Open Elicitations/),
		).toBeVisible();
		await expect(page.locator("body")).not.toContainText(
			/localhost:8090|private/,
		);
		expect(new URL(page.url()).origin).toEqual(origin);
		if (process.env.AGW_SCREENSHOTS)
			await page.screenshot({
				path: path.join(process.env.AGW_SCREENSHOTS, "challenge.png"),
				animations: "disabled",
				fullPage: true,
			});
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
