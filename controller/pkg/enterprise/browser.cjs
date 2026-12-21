const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");

async function run() {
	const browser = await chromium.launch();
	const page = await browser.newPage({
		viewport: { width: 1360, height: 800 },
	});
	const errors = [];
	page.setDefaultTimeout(6000);
	page.on("pageerror", (err) => errors.push(err.message));
	page.on("console", (m) => {
		if (m.type() === "error") console.error(m.text());
	});
	const by = (role, name) => page.getByRole(role, { name, exact: true });
	const click = (name) => by("button", name).click();
	const row = (text) => page.getByRole("row").filter({ hasText: text });
	const field = (name) => page.getByLabel(name, { exact: true });
	const snap = async (name) => {
		if (!process.env.AGW_SCREENSHOTS) return;
		await page.screenshot({
			path: path.join(process.env.AGW_SCREENSHOTS, name + ".png"),
			animations: "disabled",
			fullPage: true,
		});
	};
	try {
		await page.goto(process.env.AGW_TEST_URL);
		await expect(row("shared")).toContainText("User");
		await by("link", "Policies").click();
		await expect(row("chat")).toContainText("Attached");
		await click("Toggle theme");
		await expect(page.locator("input[type=password]")).toHaveCount(0);
		await snap("policies");
		await row("chat").getByRole("button").click();
		await expect(field("Required role")).toHaveValue("developer");
		await expect(by("button", "Delete")).toHaveCount(0);
		await page.keyboard.press("Escape");
		await click("Toggle theme");
		await by("link", "Virtual Keys").click();
		await page.reload();
		await expect(row("git")).toContainText("External");
		await row("git").getByRole("button", { name: "View" }).click();
		await expect(field("Key digest")).toBeDisabled();
		await expect(by("button", "Save")).toHaveCount(0);
		await page.keyboard.press("Escape");
		await click("Create binding");
		await field("Name").fill("design");
		const roles = page.getByRole("combobox");
		await roles.fill("designer");
		await roles.press("Enter");
		await field("Virtual key name").fill("design-assistant");
		await field("User ID").fill("morgan");
		await field("Key digest").fill("sha256:" + "c".repeat(64));
		await click("Add virtual key");
		await field("Virtual key name").last().fill("design-backup");
		await field("Key digest")
			.last()
			.fill("sha256:" + "c".repeat(64));
		await click("Save");
		await expect(
			page.getByText("Virtual key names and digests must be unique."),
		).toBeVisible();
		await field("Key digest")
			.last()
			.fill("sha256:" + "d".repeat(64));
		await click("Save");
		const created = row("design-assistant");
		await expect(created).toContainText("designer");
		await snap("virtual-keys");
		await created.getByRole("button").click();
		await field("User ID").first().fill("parker");
		await click("Save");
		await expect(created).toContainText("parker");
		await created.getByRole("button").click();
		await click("Delete");
		await page
			.getByRole("dialog", { name: "Delete design?" })
			.getByRole("button", { name: "Delete" })
			.click();
		await expect(created).toHaveCount(0);
		await by("link", "Cost Management").click();
		await expect(row("shared")).toContainText("User");
		await click("Create budget");
		await field("Name").fill("research");
		await snap("budget-editor");
		await click("Save");
		await expect(row("research")).toContainText("100,000");
		await snap("budgets");
		await row("research").getByRole("button").click();
		await expect(by("button", "Save")).toHaveCount(0);
		await click("Delete");
		await page
			.getByRole("dialog", { name: "Delete research?" })
			.getByRole("button", { name: "Delete" })
			.click();
		await expect(row("research")).toHaveCount(0);
		await by("link", "Management access").click();
		await expect(row("manager")).toHaveCount(2);
		await expect(by("button", "Create grant")).toHaveCount(0);
		await snap("access");
		expect(errors).toEqual([]);
	} catch (error) {
		console.error(errors, await page.locator("body").innerText());
		await snap("failure");
		throw error;
	} finally {
		await browser.close();
	}
}
run().catch((err) => {
	console.error(err.message);
	process.exitCode = 1;
});
