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
				viewport: { width: 1280, height: 720 },
			});
			const errors = [];
			page.on("pageerror", () => errors.push("page error"));
			page.setDefaultTimeout(8000);
			await page.addInitScript(() => localStorage.setItem("theme", "dark"));
			await page.route("**/*", (route) =>
				new URL(route.request().url()).origin === origin
					? route.continue({
							headers: { ...route.request().headers(), ...auth },
						})
					: route.abort(),
			);
			const button = (name) => page.getByRole("button", { name, exact: true });
			const snap = async (name) => {
				if (!process.env.AGW_SCREENSHOTS) return;
				await page.mouse.move(0, 0);
				await page.evaluate(() => document.fonts.ready);
				await page.screenshot({
					path: path.join(
						process.env.AGW_SCREENSHOTS,
						user + "-" + name + ".png",
					),
					fullPage: true,
					animations: "disabled",
				});
			};
			await page.goto(origin + "/ui/access/api-keys");
			const client = page.getByRole("row", { name: /client LLM only/ });
			await expect(client).toBeVisible();
			await expect(client).toContainText("Owner: alice");
			await expect(
				page.getByRole("row", { name: /baseline LLM only/ }),
			).toHaveCount(user === "alice" ? 0 : 1);
			await snap("list");
			if (user === "auditor") {
				for (const action of ["New key", "Edit key", "Delete key"])
					await expect(button(action)).toHaveCount(0);
			} else {
				await button("Edit key").click();
				await button("Edit").click();
				await expect(button("Keep existing")).toBeVisible();
				await snap("rotate");
				await page.goto(origin + "/ui/access/api-keys");
				await button("New key").click();
				await page.getByLabel("Name", { exact: true }).first().fill("project");
				await page.getByRole("button", { name: /^Budgets/ }).click();
				await expect(
					page.getByText("No budgets configured. Usage is unlimited."),
				).toBeVisible();
				await expect(page.getByText("Database required")).toHaveCount(0);
				await snap("create");
				await button("Save key").click();
				await expect(
					page.getByText("Copy your new API key", { exact: true }),
				).toBeVisible();
				await button("Done").click();
				const project = page.getByRole("row", { name: /project LLM only/ });
				await expect(project).toContainText("Owner: alice");
				await project.getByLabel("Delete key").click();
				await page
					.getByRole("dialog")
					.getByRole("button", { name: "Delete key" })
					.click();
				await expect(project).toHaveCount(0);
				await expect(client).toBeVisible();
			}
			await expect(errors).toEqual([]);
			await page.close();
		}
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e.message.split("Call log:")[0].slice(0, 300));
	process.exitCode = 1;
});
