const { chromium, expect } = require("../../ui/node_modules/@playwright/test");
const fs = require("node:fs");
const path = require("node:path");
async function run() {
	const { port, headers } = JSON.parse(fs.readFileSync(0, "utf8"));
	const origin = "http://127.0.0.1:" + port;
	const browser = await chromium.launch();
	try {
		for (const [user, auth] of Object.entries(headers)) {
			const page = await browser.newPage({
				viewport: { width: 1440, height: 900 },
			});
			const errors = [];
			page.on("pageerror", () => errors.push("page error"));
			page.setDefaultTimeout(8000);
			await page.addInitScript(() => localStorage.setItem("theme", "dark"));
			await page.route("**/*", (r) =>
				new URL(r.request().url()).origin === origin
					? r.continue({ headers: { ...r.request().headers(), ...auth } })
					: r.abort(),
			);
			const snap = async (name) => {
				if (!process.env.AGW_SCREENSHOTS) return;
				await page.mouse.move(0, 0);
				await page.evaluate(() => document.fonts.ready);
				await page.screenshot({
					path: path.join(
						process.env.AGW_SCREENSHOTS,
						user + "-" + name + ".png",
					),
					animations: "disabled",
					fullPage: true,
				});
			};
			await page.goto(origin + "/ui/llm/costs");
			const row = (name) => page.getByRole("row").filter({ hasText: name });
			const action = page.getByRole("button", { name: "Scope actions" });
			const link = (name) => page.getByRole("link", { name, exact: true });
			await expect(link("Cost Management")).toBeVisible();
			await expect(link("Dimensions")).toHaveCount(user === "operator" ? 1 : 0);
			await expect(link("Virtual Keys")).toBeVisible();
			await expect(row("personal")).toBeVisible();
			await snap("budgets");
			await row("personal").click();
			await expect(
				page.getByText("Used 110 tokens · Remaining 0 tokens"),
			).toBeVisible();
			await expect(page.getByText("Exceeded", { exact: true })).toBeVisible();
			await expect(page.locator(".budget-details")).toContainText(
				"Never resets",
			);
			await expect(page.locator(".budget-details")).not.toContainText(
				"Resets ",
			);
			await expect(row("shared")).toHaveCount(user === "alice" ? 0 : 1);
			await snap("details");
			if (user === "operator") {
				await action.click();
				await page.getByRole("menuitem", { name: "Reset usage" }).click();
				const dialog = page.getByRole("dialog");
				await expect(dialog).toContainText("user = alice");
				await snap("confirm");
				await dialog.getByRole("button", { name: "Reset usage" }).click();
				await expect(
					page.getByText("Used 0 tokens · Remaining 100 tokens"),
				).toBeVisible();
				await row("models").click();
				await expect(
					page.getByText("Near limit", { exact: true }),
				).toBeVisible();
				await expect(
					page.getByText("Within limit", { exact: true }),
				).toBeVisible();
				await snap("reset");
			} else {
				await expect(action).toHaveCount(0);
				await page.route("**/api/config/resources/llm.budget", (r) =>
					r.fulfill({ json: { resources: [] } }),
				);
				await page.getByRole("button", { name: "Refresh budgets" }).click();
				await expect(page.getByText("No budgets visible")).toBeVisible();
				await expect(page.locator(".budget-details")).toHaveCount(0);
				await snap("revoked");
			}
			await link("Virtual Keys").click();
			await expect(
				page.getByRole("heading", { name: "No API keys", exact: true }),
			).toBeVisible();
			const createKey = page.getByRole("button", {
				name: /^New (global )?key$/i,
			});
			if (user === "reader") await expect(createKey).toHaveCount(0);
			else await expect(createKey).toBeEnabled();
			await snap("keys");
			expect(errors).toEqual([]);
			await page.close();
		}
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e.message.split("Call log:")[0].slice(0, 360));
	process.exitCode = 1;
});
