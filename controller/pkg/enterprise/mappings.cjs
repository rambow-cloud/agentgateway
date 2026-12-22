const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");
async function run() {
	const [standalone, disabled, admin, reader] = process.argv.slice(2);
	const browser = await chromium.launch();
	try {
		const page = await browser.newPage({
			viewport: { width: 1440, height: 900 },
		});
		page.setDefaultTimeout(8000);
		await page.addInitScript(() => localStorage.setItem("theme", "dark"));
		const tab = page.getByRole("tab", { name: "Resource mappings" });
		const open = async (origin) => {
			await page.goto(origin + "/ui/access/directory");
			await expect(
				page.getByRole("button", { name: "Add organization" }),
			).toBeVisible();
		};
		const snap = async (name) => {
			if (!process.env.AGW_SCREENSHOTS) return;
			await page.mouse.move(0, 0);
			await page.evaluate(() => document.fonts.ready);
			await page.screenshot({
				path: path.join(process.env.AGW_SCREENSHOTS, name + ".png"),
				animations: "disabled",
			});
		};
		await open(standalone);
		const save = async (change) => {
			const result = await page.evaluate(async (body) => {
				const url = "/api/config/access";
				const { generation } = await (await fetch(url)).json();
				const res = await fetch(url + "?waitForReload=true", {
					method: "PUT",
					headers: {
						"Content-Type": "application/json",
						"If-Match": String(generation),
						"X-Requested-With": "agentgateway",
						"X-Agentgateway-Expected-Subject": encodeURIComponent(
							JSON.stringify("alice"),
						),
					},
					body: JSON.stringify(body),
				});
				return res.ok
					? "ok"
					: res.status + " " + (await res.text()).slice(0, 180);
			}, change);
			expect(result).toBe("ok");
		};
		for (const change of [
			...["alice", "staff"].map((id) => ({
				action: "saveUser",
				value: { id, name: id === "alice" ? "Alice" : "Morgan" },
			})),
			{
				action: "saveOrganization",
				value: {
					id: "north",
					name: "North",
					admins: ["alice"],
					members: ["staff"],
					allowedModels: [],
				},
			},
			{
				action: "saveWorkspace",
				value: {
					organization: "north",
					id: "support",
					name: "Support",
					allowedModels: [],
				},
			},
			{
				action: "saveWorkspace",
				value: {
					organization: "north",
					id: "design",
					name: "Design",
					allowedModels: [],
				},
			},
		]) {
			await save(change);
		}
		for (const [origin, label] of [
			[standalone, "standalone"],
			[disabled, "off"],
			[admin, "on"],
		]) {
			await open(origin);
			await page.getByRole("tab", { name: "Workspaces", exact: true }).click();
			await expect(
				page.getByRole("row").filter({ hasText: "Design" }),
			).toBeVisible();
			await expect(tab).toHaveCount(origin === admin ? 1 : 0);
			await snap(label);
		}
		await tab.click();
		const dialog = page.getByRole("dialog");
		const preview = async (target) => {
			for (const name of ["platform/assistant", "research/chat"]) {
				await page
					.getByRole("row")
					.filter({ hasText: name })
					.getByRole("checkbox")
					.check();
			}
			await page.getByRole("button", { name: "Edit mappings (2)" }).click();
			for (const [label, option] of [
				["Organization / workspace", target],
				["Dimension", "costCenter"],
			]) {
				await dialog.getByLabel(label, { exact: true }).click();
				await page
					.locator(".ant-select-item-option-content")
					.filter({ hasText: option })
					.click();
			}
			await dialog.getByLabel("User ID (optional)").fill("staff");
			await dialog.getByRole("button", { name: "Preview changes" }).click();
		};
		await preview("north / Design (design)");
		await expect(dialog.getByText("v1", { exact: true })).toHaveCount(2);
		await snap("preview");
		await dialog.getByRole("button", { name: "Confirm changes" }).click();
		await expect(dialog).toHaveCount(0);
		for (const [origin, label] of [
			[admin, "saved"],
			[reader, "reader"],
		]) {
			await open(origin);
			await tab.click();
			await expect(page.getByText("Resolved", { exact: true })).toHaveCount(2);
			await expect(page.getByText("v1", { exact: true })).toHaveCount(2);
			await expect(page.getByText("Unassigned", { exact: true })).toBeVisible();
			await expect(
				page.getByRole("button", { name: "Edit mappings" }),
			).toHaveCount(origin === admin ? 1 : 0);
			await snap(label);
		}
		await open(admin);
		await tab.click();
		await preview("north / Support (support)");
		await expect(dialog.getByText("Conflict", { exact: true })).toHaveCount(2);
		await expect(
			dialog.getByRole("button", { name: "Confirm changes" }),
		).toBeDisabled();
		await snap("conflict");
		await save({
			action: "saveOrganization",
			value: {
				id: "north",
				name: "North",
				admins: ["staff"],
				members: ["alice"],
				allowedModels: [],
			},
		});
		await expect(dialog).toHaveCount(0);
		await expect(
			page.getByText("Organization administrator required", { exact: false }),
		).toBeVisible();
		await expect(page.getByText("research/chat", { exact: true })).toHaveCount(
			0,
		);
		await snap("revoked");
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
