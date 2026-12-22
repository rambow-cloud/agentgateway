const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");

async function run() {
	const browser = await chromium.launch();
	try {
		const [admin, restricted] = process.argv.slice(2);
		for (const [mode, base] of [
			["kubernetes", admin + "/ui/"],
			["restricted", restricted + "/ui/"],
			["standalone", process.env.AGW_STANDALONE_URL],
		]) {
			if (!base) continue;
			const page = await browser.newPage({
				viewport: { width: 1440, height: 900 },
			});
			await page.addInitScript(() => localStorage.setItem("theme", "dark"));
			const errors = [];
			page.on("pageerror", (e) => errors.push(e.message));
			await page.goto(base + "llm/costs");
			const row = (name) => page.getByRole("row").filter({ hasText: name });
			const snap = async (name) => {
				if (!process.env.AGW_SCREENSHOTS) return;
				await page.mouse.move(0, 0);
				await page.evaluate(() => document.fonts.ready);
				await page.screenshot({
					path: path.join(
						process.env.AGW_SCREENSHOTS,
						mode,
						"budget-" + name + ".png",
					),
					animations: "disabled",
					fullPage: true,
				});
			};
			await expect(
				page.getByRole("tab", { name: "Budgets", exact: true }),
			).toHaveAttribute("aria-selected", "true");
			await expect(row("per-key-budgets")).toContainText("25 tokens");
			await expect(row("global")).toHaveCount(mode === "restricted" ? 0 : 1);
			if (mode === "standalone")
				await expect(page.getByRole("progressbar")).toHaveCount(2);
			else
				await expect(page.getByText("Usage unavailable").first()).toBeVisible();
			if (mode === "kubernetes") {
				await expect(row("global")).toContainText("PartiallyValid");
				await expect(row("per-key-budgets")).toContainText(
					"EnforcementUnavailable",
				);
				await row("global").click();
				await expect(
					page.getByText("Unknown time zone · Using UTC"),
				).toBeVisible();
			} else {
				await expect(page.getByText("PartiallyValid")).toHaveCount(0);
				await expect(page.getByText("EnforcementUnavailable")).toHaveCount(0);
			}
			await snap("list");
			const input = page.getByRole("textbox", { name: "Search budgets" });
			await input.fill("PER-key");
			await expect(row("global")).toHaveCount(0);
			await row("per-key-budgets").click();
			await expect(page.getByText("user = alice")).toBeVisible();
			if (mode === "kubernetes")
				await expect(
					page.getByText("Unknown dimension: department"),
				).toBeVisible();
			else await expect(page.getByText(/department/)).toHaveCount(0);
			await snap("details");
			await input.fill("no-such-budget");
			await expect(page.getByText("No matching budgets")).toBeVisible();
			await snap("search");
			if (mode === "standalone") {
				const list = "**/api/config/resources/llm.budget";
				await page.route(list, (route) =>
					route.fulfill({
						json: {
							resources: [
								{
									id: "invalid",
									value: {
										name: "invalid",
										limit: { amount: 10, unit: "Tokens" },
									},
								},
							],
						},
					}),
				);
				await expect(page.getByText("Could not load budgets")).toBeVisible({
					timeout: 15000,
				});
				await page.unroute(list);
				await page.getByRole("button", { name: "Retry" }).click();
				await expect(page.getByText("No matching budgets")).toBeVisible();
			}
			expect(errors).toEqual([]);
			await page.close();
		}
	} finally {
		await browser.close();
	}
}
run().catch((err) => {
	console.error(err);
	process.exitCode = 1;
});
