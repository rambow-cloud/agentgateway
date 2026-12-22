const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");
async function run() {
	const browser = await chromium.launch();
	try {
		const page = await browser.newPage({
			viewport: { width: 1360, height: 1000 },
		});
		await page.addInitScript(() => localStorage.setItem("theme", "dark"));
		const snap = async (name) => {
			await expect(page.locator("body")).not.toContainText(
				/private-node|openai-secret|private-status/,
			);
			if (!process.env.AGW_SCREENSHOTS) return;
			await page.mouse.move(0, 0);
			await page.evaluate(() => document.fonts.ready);
			await page.screenshot({
				path: path.join(process.env.AGW_SCREENSHOTS, name + ".png"),
				animations: "disabled",
				fullPage: true,
			});
		};
		const cell = (text) => page.getByRole("cell", { name: text, exact: true });
		const button = (name) => page.getByRole("button", { name, exact: true });
		await page.goto(process.argv[2] + "/ui/inventory/destinations");
		await expect(button("chat")).toHaveCount(3);
		await expect(cell("Partial")).toBeVisible();
		await snap("destinations");
		const target = (kind) =>
			page
				.getByRole("row")
				.filter({ has: cell(kind) })
				.getByRole("button", { name: "chat" });
		await target("Service").click();
		await page.reload();
		await expect(cell("192.0.2.10")).toBeVisible();
		await expect(cell("192.0.2.11")).toBeVisible();
		await expect(cell("No")).toBeVisible();
		await snap("service");
		await button("Back to list").click();
		await target("EnterpriseAgentgatewayBackend").click();
		await expect(cell("chat.example.test")).toBeVisible();
		await expect(cell("192.0.2.10")).toHaveCount(0);
		await snap("backend");
		await page.goto(process.argv[2] + "/ui/inventory/models");
		await expect(cell("gpt-*")).toBeVisible();
		await expect(button("gpt-5.4-nano")).toBeVisible();
		await snap("models");
		await page.getByRole("textbox", { name: "Search models" }).fill("#tls");
		await expect(cell("gpt-*")).toHaveCount(0);
		await button("gpt-5.4-nano").click();
		await expect(page.getByText("https://api.openai.com/v1")).toBeVisible();
		await expect(cell("BackendNotFound")).toBeVisible();
		await expect(cell("http")).toBeVisible();
		await expect(cell("tls")).toBeVisible();
		await snap("listeners");
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
