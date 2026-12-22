const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");
const fs = require("node:fs");
async function run() {
	const { origin, headers } = JSON.parse(fs.readFileSync(0, "utf8"));
	const browser = await chromium.launch();
	try {
		const page = await browser.newPage({
			viewport: { width: 1440, height: 900 },
		});
		await page.addInitScript(() => localStorage.setItem("theme", "dark"));
		let role;
		await page.route("**/*", (r) =>
			new URL(r.request().url()).origin === origin
				? r.continue({
						headers: { ...r.request().headers(), ...headers[role] },
					})
				: r.abort(),
		);
		const button = (name) => page.getByRole("button", { name, exact: true });
		const link = (name) => page.getByRole("link", { name, exact: true });
		const snap = async (name) => {
			if (!process.env.AGW_SCREENSHOTS) return;
			await page.evaluate(() => document.fonts.ready);
			await page.screenshot({
				path: path.join(
					process.env.AGW_SCREENSHOTS,
					role + "-" + name + ".png",
				),
				animations: "disabled",
				fullPage: true,
			});
		};
		for (role of ["readers", "writers", "admins"]) {
			const admin = role === "admins",
				write = role !== "readers";
			await page.goto(origin + "/ui/llm/costs");
			await expect(
				page.getByRole("row").filter({ hasText: "team-budgets" }),
			).toBeVisible();
			await expect(button("Create Budget")).toHaveCount(write ? 1 : 0);
			await expect(button("Edit team-budgets")).toHaveCount(write ? 1 : 0);
			await expect(button("Delete team-budgets")).toHaveCount(write ? 1 : 0);
			await expect(link("Virtual Keys")).toHaveCount(admin ? 1 : 0);
			await snap("budgets");
			const result = await page.evaluate(
				async () => (await fetch("/api/config/virtual-keys")).status,
			);
			expect(result).toBe(admin ? 200 : 403);
			await link("Dimensions").click();
			await expect(button("Expand Group")).toBeVisible();
			await expect(button("Add attribute")).toHaveCount(write ? 1 : 0);
			await snap("dimensions");
		}
		await link("Virtual Keys").click();
		const create = button("Create Virtual API Key");
		await expect(create).toBeVisible();
		await snap("keys");
		role = "readers";
		await page.evaluate(() =>
			document.dispatchEvent(new Event("visibilitychange")),
		);
		await expect(link("Virtual Keys")).toHaveCount(0, { timeout: 15000 });
		await expect(create).toHaveCount(0);
		await expect(page.getByText("Access unavailable")).toBeVisible();
		await snap("revoked");
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
