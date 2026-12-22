const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");

async function run() {
	const browser = await chromium.launch();
	try {
		const [admin, restricted, reader, policy] = process.argv.slice(2);
		for (const [mode, base] of [
			["kubernetes", admin + "/ui/"],
			["restricted", restricted + "/ui/"],
			["policy", policy && policy + "/ui/"],
			["standalone", process.env.AGW_STANDALONE_URL],
			["reader", reader && reader + "/ui/"],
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
			await expect(row("per-key-budgets")).toContainText(
				reader && mode !== "standalone" ? "100 tokens" : "25 tokens",
			);
			await expect(row("global")).toHaveCount(mode === "restricted" ? 0 : 1);
			const input = page.getByRole("textbox", { name: "Search budgets" });
			if (reader && (mode === "kubernetes" || mode === "reader")) {
				const cards = page.locator(".budget-card strong");
				await expect(cards).toHaveText(["3", "1", "1"]);
				await expect(
					row("per-key-budgets").getByRole("progressbar"),
				).toHaveCount(2);
				await expect(
					page.getByRole("button", { name: "Create Budget" }),
				).toHaveCount(mode === "reader" ? 0 : 1);
				await expect(row("unassigned")).toContainText("Not enforced");
				await snap("list");
				await row("unassigned").getByText("Not enforced").hover();
				await expect(page.getByRole("tooltip")).toContainText(
					"No budget enforcement policy",
				);
				await page.mouse.move(0, 0);
				await page.locator(".budget-card.exceeded").click();
				await expect(row("global")).toHaveCount(0);
				await input.fill("PER-key");
				await row("per-key-budgets").click();
				const used = page.getByText("Used 110 tokens · Remaining 0 tokens");
				await expect(used).toBeVisible();
				await expect(
					page.getByRole("button", { name: "Scope actions" }),
				).toHaveCount(0);
				await expect(
					page.getByText("Used $3.25 · Remaining $6.75"),
				).toBeVisible();
				const refresh = async () => {
					const next = page.waitForResponse((r) =>
						r.url().endsWith("/api/config/resources/llm.budget"),
					);
					await page.getByRole("button", { name: "Refresh budgets" }).click();
					await next;
				};
				await refresh();
				await expect(input).toHaveValue("PER-key");
				await expect(used).toBeVisible();
				await expect(page.locator(".budget-card.exceeded")).toHaveAttribute(
					"aria-pressed",
					"true",
				);
				await snap("details");
				await input.fill("no-such-budget");
				await expect(page.getByText("No matching budgets")).toBeVisible();
				await snap("search");
				await page.locator(".budget-card.all").click();
				await input.clear();
				const list = "**/api/config/resources/llm.budget";
				await page.route(list, (route) =>
					route.fulfill({ json: { resources: [] } }),
				);
				await refresh();
				await expect(page.getByText("No budgets visible")).toBeVisible();
				await expect(used).toHaveCount(0);
				await page.unroute(list);
				await page.route(list, (route) => route.fulfill({ status: 403 }));
				await refresh();
				await expect(page.getByText("Access unavailable")).toBeVisible();
				await expect(page.getByRole("progressbar")).toHaveCount(0);
				expect(errors).toEqual([]);
				await page.close();
				continue;
			}
			if (mode === "standalone")
				await expect(page.getByRole("progressbar")).toHaveCount(2);
			else
				await expect(page.getByText("Usage unavailable").first()).toBeVisible();
			if (mode === "kubernetes" || mode === "policy") {
				await expect(row("global")).toContainText("PartiallyValid");
				await expect(row("per-key-budgets")).toContainText("Not enforced");
				await row("global").click();
				await expect(
					page.getByText("Unknown time zone · Using UTC"),
				).toBeVisible();
			} else {
				await expect(page.getByText("PartiallyValid")).toHaveCount(0);
				await expect(page.getByText("EnforcementUnavailable")).toHaveCount(0);
			}
			await snap("list");
			await input.fill("PER-key");
			await expect(row("global")).toHaveCount(0);
			await row("per-key-budgets").click();
			await expect(page.getByText("user = alice")).toBeVisible();
			if (mode === "kubernetes" || mode === "policy")
				await expect(
					page.getByText("Unknown dimension: department"),
				).toBeVisible();
			else await expect(page.getByText(/department/)).toHaveCount(0);
			if (mode === "standalone") {
				await expect(
					page.getByText("Used 0 tokens · Remaining 25 tokens"),
				).toBeVisible();
			}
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
