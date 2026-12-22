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
		const nav = page.getByRole("navigation", { name: "Primary" });
		const link = (name) => nav.getByRole("link", { name, exact: true });
		const snap = async (name) => {
			if (!process.env.AGW_SCREENSHOTS) return;
			await page.evaluate(() => document.fonts.ready);
			await page.screenshot({
				path: path.join(process.env.AGW_SCREENSHOTS, name + ".png"),
				fullPage: true,
				animations: "disabled",
			});
		};
		const origins = process.argv.slice(2);
		for (const [i, label] of [
			"reader",
			"writer",
			"admin",
			"read-only",
			"off",
		].entries()) {
			await page.goto(origins[i] + "/ui/llm/costs");
			await expect(
				page.getByRole("heading", { name: "Cost Management" }),
			).toBeVisible();
			if (i !== 4)
				await page.getByRole("tab", { name: "Legacy budgets" }).click();
			await expect(link("Cost Management")).toHaveCount(i === 4 ? 0 : 1);
			await expect(link("Virtual Keys")).toHaveCount(
				i === 2 || i === 3 ? 1 : 0,
			);
			await expect(
				page.getByRole("button", { name: "Create budget" }),
			).toHaveCount(i === 1 || i === 2 ? 1 : 0);
			await expect(
				page.getByText("Cost management writes are disabled."),
			).toHaveCount(i === 3 ? 1 : 0);
			if (i === 4)
				await expect(page.getByText("Access unavailable")).toBeVisible();
			else await expect(page.getByText("design-budgets")).toBeVisible();
			await snap(label + "-costs");
			if (i === 0 || i === 2) {
				await page.goto(origins[i] + "/ui/llm/logs");
				await expect(
					page.getByText("Telemetry is not configured", { exact: true }),
				).toBeVisible();
				await snap(label + "-tracing");
				await page.goto(origins[i] + "/ui/llm/analytics");
				await expect(
					page.getByText("Request logs are not configured", {
						exact: true,
					}),
				).toBeVisible();
				await expect(
					page.getByRole("button", { name: "Export", exact: true }),
				).toHaveCount(0);
				await expect(
					page.getByRole("link", { name: "View budgets" }),
				).toBeVisible();
				await snap(label + "-analytics");
			}
			await page.goto(origins[i] + "/ui/access/api-keys");
			if (i === 2 || i === 3) {
				await expect(
					page.getByRole("heading", { name: "Virtual API Keys" }),
				).toBeVisible();
				await expect(
					page.getByRole("button", { name: "Create Virtual API Key" }),
				).toHaveCount(i === 2 ? 1 : 0);
				await snap(label + "-key-sets");
				await page.getByRole("button", { name: "Key actions" }).click();
				await page.getByText("Legacy bindings", { exact: true }).click();
			}
			await expect(
				page.getByRole("button", { name: "Create binding" }),
			).toHaveCount(i === 2 ? 1 : 0);
			if (i !== 2 && i !== 3)
				await expect(page.getByText("Access unavailable")).toBeVisible();
			else await expect(page.getByText("design-roles")).toBeVisible();
			await snap(label + "-keys");
		}
		// A legacy proxy user can delete an existing budget without create.
		// The list grant stays the same when an operator disables writes.
		let readOnly = false;
		await page.route("**/api/runtime", async (route) => {
			const response = await route.fetch();
			const json = await response.json();
			json.ui.governance.permissions.budgets = ["list"];
			json.ui.features.costManagementWrites = !readOnly;
			await route.fulfill({ response, json });
		});
		await page.goto(origins[2] + "/ui/llm/costs");
		await page.getByRole("tab", { name: "Legacy budgets" }).click();
		const details = page.getByRole("button", { name: "Details" });
		const del = page.getByRole("button", { name: "Delete" });
		await details.click();
		await expect(del).toBeVisible();
		await del.click();
		const prompt = page.getByText("Delete design-budgets?");
		await expect(prompt).toBeVisible();
		await page.route("**/api/budgets/design-budgets?permissions", (route) =>
			route.fulfill({ json: { delete: false, update: false } }),
		);
		await expect(prompt).toHaveCount(0, { timeout: 13000 });
		await expect(del).toHaveCount(0);
		await page.unroute("**/api/budgets/design-budgets?permissions");
		await expect(del).toBeVisible({ timeout: 13000 });
		readOnly = true;
		await page.evaluate(() =>
			document.dispatchEvent(new Event("visibilitychange")),
		);
		await expect(
			page.getByText("Cost management writes are disabled."),
		).toBeVisible({ timeout: 13000 });
		await expect(del).toHaveCount(0);
		await details.click();
		await expect(page.getByText(/Managed in the UI/)).toBeVisible();
		await expect(del).toHaveCount(0);
	} finally {
		await browser.close();
	}
}
run().catch((err) => {
	console.error(err);
	process.exitCode = 1;
});
