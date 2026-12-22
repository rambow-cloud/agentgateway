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
		if (process.argv[3]) return await verifyScope(page);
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
async function verifyScope(page) {
	const snap = async (name) => {
		if (!process.env.AGW_SCREENSHOTS) return;
		await page.mouse.move(0, 0);
		await page.evaluate(() => document.fonts.ready);
		await page.screenshot({
			path: path.join(process.env.AGW_SCREENSHOTS, name + ".png"),
			fullPage: true,
			animations: "disabled",
		});
	};
	await page.addInitScript(() => localStorage.setItem("theme", "dark"));
	await page.goto(process.argv[2] + "/ui/inventory/routes");
	const orders = page.getByRole("button", { name: "orders", exact: true });
	await expect(orders).toHaveCount(2);
	await snap("all-namespaces");
	await page.getByRole("combobox", { name: "Namespace", exact: true }).click();
	await page
		.locator(".ant-select-item-option")
		.filter({ hasText: "team-b" })
		.click();
	await expect(orders).toHaveCount(1);
	await expect(page).toHaveURL(/namespace=team-b/);
	await snap("team-b");
	await orders.click();
	await expect(page).toHaveURL(/resource=/);
	await page.reload();
	await expect(
		page.getByRole("heading", { name: "orders", exact: true }),
	).toBeVisible();
	await expect(page.getByText("team-b", { exact: true })).toBeVisible();
	await snap("team-b-details");
	const { pathname, search } = new URL(page.url());
	await page.goto(process.argv[3] + pathname + search);
	await expect(
		page.getByText("Resource unavailable", { exact: true }),
	).toBeVisible();
	await expect(page.getByText("orders", { exact: true })).toHaveCount(0);
	await snap("restricted");
}
run().catch((err) => {
	console.error(err);
	process.exitCode = 1;
});
