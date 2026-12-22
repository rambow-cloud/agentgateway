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
		page.setDefaultTimeout(7500);
		await page.addInitScript(() => localStorage.setItem("theme", "dark"));
		page.on("pageerror", (err) => console.error(err.message));
		for (const [index, origin] of process.argv.slice(2).entries()) {
			const prefix = ["standalone", "k8s", "k8s-granted"][index];
			const snap = async (name) => {
				if (!process.env.AGW_SCREENSHOTS) return;
				await page.mouse.move(0, 0);
				await page.evaluate(() => document.fonts.ready);
				await page.screenshot({
					path: path.join(
						process.env.AGW_SCREENSHOTS,
						prefix + "-" + name + ".png",
					),
					animations: "disabled",
				});
			};
			try {
				await page.goto(origin + "/ui/llm/logs");
				const input = page.getByRole("searchbox", { name: "Search spans" });
				const row = page.getByRole("row").filter({ hasText: "POST /openai/*" });
				await expect(row).toBeVisible();
				await expect(page.locator(".span-id")).toHaveCount(index ? 2 : 1);
				await snap("list");
				await input.fill("hidden-cluster");
				await input.press("Enter");
				await expect(row).toHaveCount(0);
				await input.clear();
				await row.click();
				const detail = page.locator(".trace-props");
				await expect(detail).toContainText("agentgateway-proxy");
				await expect(page.locator(".trace-flow button")).toHaveCount(
					index ? 2 : 1,
				);
				if (!index) {
					await expect(detail).toContainText("Show the sample");
					await expect(detail).toContainText("Sample result");
				}
				await snap("detail");
				if (index) {
					await page
						.locator(".trace-flow button")
						.filter({ hasText: "chat" })
						.click();
					await expect(detail).toContainText(
						index === 2 ? "private prompt" : "[redacted - permission denied]",
					);
					if (index === 1)
						await expect(page.locator("body")).not.toContainText("private ");
					await snap("payload");
				}
				await page.getByRole("button", { name: "Back to traces" }).click();
				await expect(row).toBeVisible();
				await page.getByRole("button", { name: "Request logs" }).click();
				await expect(page.locator(".trace-controls")).toHaveCount(0);
			} catch (e) {
				console.error(
					prefix,
					(await page.locator("body").innerText()).slice(0, 900),
				);
				throw e;
			}
		}
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
