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
				/private-status|private-description|private-import|private.example/,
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
		const by = (role, name) => page.getByRole(role, { name, exact: true });
		const button = (name) => by("button", name);
		const go = async (url) => {
			await page.goto(url + "/ui/traffic/policies");
			await expect(by("cell", "Partial")).toBeVisible();
			await by("textbox", "Search policies").fill("basic-auth");
			await expect(button("basic-auth")).toHaveCount(2);
			await expect(by("cell", "Not attached")).toBeVisible();
		};
		const open = async (kind) =>
			page
				.getByRole("row")
				.filter({ has: by("cell", kind) })
				.getByRole("button", { name: "basic-auth" })
				.click();
		await go(process.argv[2]);
		await expect(by("cell", "Active")).toBeVisible();
		await snap("policy-list");
		await open("AgentgatewayPolicy");
		await expect(by("cell", "Attachment summary")).toBeVisible();
		await snap("policy-missing");
		await button("Back to list").click();
		await open("EnterpriseAgentgatewayPolicy");
		await page.reload();
		const link = by("link", "HTTPRoute · chat");
		await expect(link).toBeVisible();
		await snap("policy-details");
		await button("JSON Viewer").click();
		await expect(page.locator("pre")).toContainText("[redacted]");
		await expect(page.locator("pre")).not.toContainText("private");
		await snap("policy-json");
		await page.keyboard.press("Escape");
		await link.click();
		await expect(by("heading", "chat")).toBeVisible();
		await go(process.argv[3]);
		await expect(page.locator("body")).not.toContainText("chat");
		await open("EnterpriseAgentgatewayPolicy");
		await expect(button("JSON Viewer")).toBeVisible();
		await expect(page.locator("body")).not.toContainText("chat");
		await snap("policy-restricted");
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
