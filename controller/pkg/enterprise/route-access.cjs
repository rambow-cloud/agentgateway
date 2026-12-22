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
		for (const i of [0, 1]) {
			if (!i) await page.goto(process.argv[2] + "/ui/inventory/routes");
			else console.log("revoke");
			await expect(page.getByRole("heading", { name: "Routes" })).toBeVisible();
			await expect(
				i
					? page.getByRole("img", { name: "No data" })
					: page.getByText("orders", { exact: true }),
			).toBeVisible({ timeout: 15000 });
			await expect(page.getByText("private", { exact: true })).toHaveCount(0);
			await expect(page.getByText("orders", { exact: true })).toHaveCount(
				i ? 0 : 1,
			);
			if (process.env.AGW_SCREENSHOTS) {
				await page.evaluate(() => document.fonts.ready);
				await page.screenshot({
					path: path.join(
						process.env.AGW_SCREENSHOTS,
						i ? "revoked.png" : "allowed.png",
					),
					fullPage: true,
					animations: "disabled",
				});
			}
		}
	} finally {
		await browser.close();
	}
}
run().catch((err) => {
	console.error(err);
	process.exitCode = 1;
});
