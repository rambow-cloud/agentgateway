const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");

async function run() {
	const browser = await chromium.launch();
	try {
		const [writer, reader] = process.argv.slice(2);
		for (const [mode, base] of [
			["reader", reader + "/ui/"],
			["kubernetes", writer + "/ui/"],
			["standalone", process.env.AGW_STANDALONE_URL],
			["managed", process.env.AGW_MANAGED_FILE_URL],
		]) {
			if (!base) continue;
			const page = await browser.newPage({
				viewport: { width: 1280, height: 720 },
			});
			page.setDefaultTimeout(10000);
			const errors = [];
			page.on("pageerror", (e) => errors.push(e.message));
			await page.addInitScript(() => localStorage.setItem("theme", "dark"));
			await page.goto(base + "llm/dimensions");
			const by = (role, name) => page.getByRole(role, { name, exact: true });
			const button = (name) => by("button", name);
			const snap = async (name) => {
				if (!process.env.AGW_SCREENSHOTS) return;
				await page.evaluate(() => document.fonts.ready);
				await page.mouse.move(0, 0);
				await page.screenshot({
					path: path.join(
						process.env.AGW_SCREENSHOTS,
						mode,
						"dimensions-" + name + ".png",
					),
					animations: "disabled",
					fullPage: true,
				});
			};
			await expect(by("heading", "Scopes & Attributes")).toBeVisible();
			await expect(by("link", "Dimensions")).toHaveAttribute(
				"href",
				"/ui/llm/dimensions",
			);
			await snap("list");
			if (mode === "reader" || mode === "managed") {
				await expect(button("Save Changes")).toHaveCount(0);
				await expect(button("Add attribute")).toHaveCount(0);
				await button(
					mode === "reader" ? "Expand Group" : "Expand group",
				).click();
				await expect(page.getByLabel("CEL expression")).toHaveAttribute(
					"readonly",
					"",
				);
				await snap("readonly");
				await page.close();
				continue;
			}
			if (mode === "kubernetes" || process.env.AGW_DIMENSION_BUDGET) {
				await button(
					mode === "kubernetes" ? "Remove Virtual Key" : "Remove virtualKey",
				).click();
				await expect(
					page.getByText("Referenced by visible budgets"),
				).toBeVisible();
				await expect(
					page.getByText(/team-budgets.*virtualKey/).first(),
				).toBeVisible();
				await snap("references");
				await button("Save Changes").click();
				await expect(page.getByText("Could not save dimensions")).toBeVisible();
				await button("Discard changes").click();
				await expect(button("Discard changes")).toHaveCount(0);
			}
			const openBudgetScope = async (expected) => {
				await page.goto(base + "llm/costs");
				const managed = mode === "kubernetes";
				await button(managed ? "Create Budget" : "New budget").click();
				await button(managed ? "Add subject pair" : "Add matcher").click();
				await by("combobox", "Dimension").press("ArrowDown");
				const menu = page.locator(".ant-select-dropdown:visible");
				const scopes = menu
					.locator(".ant-select-item-option-content")
					.filter({ hasText: /^(User|Group)$/ });
				await expect(scopes).toHaveText(expected);
				return menu;
			};
			if (mode === "kubernetes") {
				await openBudgetScope(["Group", "User"]);
				await snap("budget-before");
				await page.goto(base + "llm/dimensions");
			}
			if (mode === "kubernetes") await button("Move User up").click();
			await button("Add attribute").click();
			const field = (name) => page.getByLabel(name, { exact: true });
			await field("Identifier").fill("user");
			await field("CEL expression").fill("jwt.costCenter");
			await expect(button("Save Changes")).toBeDisabled();
			await expect(
				page.getByText(/Use each identifier only once/),
			).toBeVisible();
			await field("Identifier").fill("provider");
			await expect(
				page.getByText(/Model and provider are reserved dimensions/),
			).toBeVisible();
			await field("Identifier").fill("costCenter");
			if (mode === "kubernetes")
				await field("Display name").fill("Cost Center");
			await snap("edit");
			await button("Save Changes").click();
			await expect(by("dialog", "Review dimension changes")).toBeVisible();
			await expect(page.locator(".monaco-diff-editor").first()).toBeVisible({
				timeout: 15000,
			});
			await expect(
				page
					.locator(".monaco-diff-editor .view-lines")
					.filter({ hasText: "costCenter" })
					.first(),
			).toBeVisible();
			await button("Cancel").click();
			await expect(page.locator(".monaco-diff-editor")).toHaveCount(0);
			await field("CEL expression").fill("jwt.costCenterUpdated");
			await button("Save Changes").click();
			await expect(
				page
					.locator(".monaco-diff-editor .view-lines")
					.filter({ hasText: "costCenterUpdated" })
					.first(),
			).toBeVisible();
			await snap("diff");
			await button("Apply changes").click();
			await expect(button("Discard changes")).toHaveCount(0);
			await page.reload();
			const label = mode === "kubernetes" ? "Cost Center" : "costCenter";
			await button("Expand " + label).click();
			await expect(field("CEL expression")).toHaveValue(
				"jwt.costCenterUpdated",
			);
			if (mode === "kubernetes")
				await expect(button("Move User up")).toBeDisabled();
			await snap("saved");
			await field("CEL expression").fill("jwt.newValue");
			const result = await page.evaluate(async () => {
				const url = "/api/config/dimensions";
				const config = await (await fetch(url)).json();
				config.value.attributes.find((d) => d.id === "costCenter").expression =
					"jwt.external";
				return (
					await fetch(url, {
						method: "PUT",
						headers: {
							"If-Match": config.resourceVersion,
							"Content-Type": "application/json",
							"X-Requested-With": "agentgateway",
						},
						body: JSON.stringify(config.value),
					})
				).status;
			});
			expect(result).toBe(200);
			await button("Save Changes").click();
			await expect(page.getByText("Dimensions changed")).toBeVisible();
			await snap("conflict");
			await button("Reload").click();
			await button("Expand " + label).click();
			await expect(field("CEL expression")).toHaveValue("jwt.external");
			const menu = await openBudgetScope(["User", "Group"]);
			const choice = menu.getByText(label, { exact: true }).last();
			await choice.scrollIntoViewIfNeeded();
			await snap("budget-options");
			await choice.click();
			await expect(page.locator(".budget-subjects")).toContainText(label);
			await snap("budget-selected");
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
