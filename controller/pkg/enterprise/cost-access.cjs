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
				page.getByRole("heading", { name: "LLM Costs" }),
			).toBeVisible();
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
			await page.goto(origins[i] + "/ui/access/api-keys");
			await expect(
				page.getByRole("heading", { name: "API Keys" }),
			).toBeVisible();
			await expect(
				page.getByRole("button", { name: "Create binding" }),
			).toHaveCount(i === 2 ? 1 : 0);
			if (i !== 2 && i !== 3)
				await expect(page.getByText("Access unavailable")).toBeVisible();
			else await expect(page.getByText("design-roles")).toBeVisible();
			await snap(label + "-keys");
		}
	} finally {
		await browser.close();
	}
}
run().catch((err) => {
	console.error(err);
	process.exitCode = 1;
});
