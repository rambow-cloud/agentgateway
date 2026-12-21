// Optional smoke test. The short-lived, namespace-bound token arrives via stdin.
const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const fs = require("node:fs");
async function run() {
	const browser = await chromium.launch();
	try {
		const page = await browser.newPage();
		page.setDefaultTimeout(6000);
		await page.goto(process.env.AGW_TEST_URL);
		await page.locator("#token").fill(fs.readFileSync(0, "utf8"));
		const click = (name) =>
			page.getByRole("button", { name, exact: true }).click();
		await click("Connect");
		await expect(page.locator("#namespace")).toHaveText("red");
		await click("Role bindings");
		await expect(
			page.getByRole("row").filter({ hasText: "git" }),
		).toContainText("External");
		await click("Create");
		await page.locator("#name").fill("browser-check");
		await page
			.locator("#spec")
			.fill(
				JSON.stringify({
					roles: ["developer"],
					subjects: [
						{ virtualKey: "bob", keyHash: "sha256:" + "c".repeat(64) },
					],
				}),
			);
		await click("Save");
		const row = page.getByRole("row").filter({ hasText: "browser-check" });
		await row.getByRole("button", { name: "Manage" }).click();
		await page
			.locator("#spec")
			.fill(
				JSON.stringify({
					roles: ["reader"],
					subjects: [
						{ virtualKey: "bob", keyHash: "sha256:" + "c".repeat(64) },
					],
				}),
			);
		await click("Save");
		await expect(page.locator("dialog")).not.toBeVisible();
		await row.getByRole("button", { name: "Manage" }).click();
		await expect(page.locator("#spec")).toHaveValue(/reader/);
		page.once("dialog", (d) => d.accept());
		await click("Delete");
		await expect(row).toHaveCount(0);
		await click("Budgets");
		await expect(page.locator("#error")).toContainText("Access denied");
	} finally {
		await browser.close();
	}
}
run().catch((err) => {
	console.error(err.message);
	process.exitCode = 1;
});
