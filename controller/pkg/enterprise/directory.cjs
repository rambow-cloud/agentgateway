const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");

async function run() {
	const browser = await chromium.launch();
	try {
		const page = await browser.newPage({
			viewport: { width: 1440, height: 900 },
		});
		page.setDefaultTimeout(7000);
		const errors = [];
		page.on("pageerror", () => errors.push("page error"));
		await page.addInitScript(() => localStorage.setItem("theme", "dark"));
		const [standalone, kubernetes, member, provisioner] = process.argv.slice(2);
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
				fullPage: true,
			});
		};
		const button = (name) => page.getByRole("button", { name, exact: true });
		const row = (name) => page.getByRole("row").filter({ hasText: name });
		const dialog = page.getByRole("dialog");
		async function save(id, name) {
			if (id) await dialog.getByLabel("ID", { exact: true }).fill(id);
			await dialog.getByLabel("Name", { exact: true }).fill(name);
			const write = page.waitForResponse(
				(r) =>
					r.url().includes("/api/config/access?") &&
					r.request().method() === "PUT",
			);
			await dialog.getByRole("button", { name: "Save", exact: true }).click();
			const response = await write;
			expect(response.status()).toBe(200);
			await expect(dialog).toHaveCount(0);
		}
		await open(standalone);
		await button("Add organization").click();
		await save("engineering", "Engineering");
		await expect(row("Engineering")).toBeVisible();
		await open(kubernetes);
		await row("Engineering")
			.getByRole("button", { name: "Add workspace" })
			.click();
		await save("design", "Design");
		const tab = page.getByRole("tab", { name: "Workspaces", exact: true });
		await tab.click();
		await expect(row("Design")).toBeVisible();
		await open(standalone);
		await tab.click();
		await row("Design")
			.getByRole("button", { name: "Edit", exact: true })
			.click();
		await save(null, "Product Design");
		const generation = await page.evaluate(
			async () => (await (await fetch("/api/config/access")).json()).generation,
		);
		for (const [label, origin] of [
			["kubernetes", kubernetes],
			["standalone", standalone],
		]) {
			await open(origin);
			await expect(row("Engineering")).toBeVisible();
			await expect(page.getByText("Access unavailable")).toHaveCount(0);
			await snap(label + "-organizations");
			await tab.click();
			await expect(row("Product Design")).toBeVisible();
			await snap(label + "-workspaces");
			const status = await page.evaluate(
				async (revision) =>
					(
						await fetch("/api/config/access?waitForReload=true", {
							method: "PUT",
							headers: {
								"X-Requested-With": "agentgateway",
								"Content-Type": "application/json",
								"If-Match": String(revision - 1),
								"X-Agentgateway-Expected-Subject": encodeURIComponent(
									JSON.stringify("alice"),
								),
							},
							body: JSON.stringify({
								action: "removeWorkspace",
								organization: "engineering",
								id: "design",
							}),
						})
					).status,
				generation,
			);
			expect(status).toBe(412);
		}
		// Only the modal lifecycle uses a synthetic key. No credentials in screenshots.
		await page.clock.install();
		const scope = {
			organization: "engineering",
			workspace: "design",
			user: "alice",
		};
		let state = "allowed",
			issued = false;
		await page.route("**/api/config/access**", async (route) => {
			if (route.request().method() === "PUT") {
				issued = true;
				return route.fulfill({ json: { key: "fixture-only", generation: 21 } });
			}
			if (state === "denied")
				return route.fulfill({ status: 403, body: "Access denied" });
			const res = await route.fetch();
			const json = await res.json();
			json.generation = issued ? 21 : 20;
			json.bindings = [{ scope, role: "developer", allowedModels: [] }];
			json.permissions.issueKeys = state === "allowed" ? [scope] : [];
			json.keys = issued ? [{ scope, name: "fixture", id: "issued" }] : [];
			return route.fulfill({ json });
		});
		for (const next of ["revoked", "denied"]) {
			issued = false;
			await open(kubernetes);
			await page.getByRole("tab", { name: "Memberships" }).click();
			await button("Issue key").click();
			await dialog.getByLabel("Name", { exact: true }).fill("fixture");
			await dialog.getByRole("button", { name: "Issue key" }).click();
			await expect(dialog).toContainText("fixture-only");
			await page.waitForLoadState("networkidle");
			state = next;
			await page.clock.fastForward(11000);
			await expect(dialog).toHaveCount(0);
			state = "allowed";
			if (next === "denied") await button("Retry").click();
			else await button("Refresh").click();
			await expect(
				button("Add organization").or(button("Issue key")),
			).toBeVisible();
			await expect(page.getByText("fixture-only")).toHaveCount(0);
		}
		await page.unroute("**/api/config/access**");
		const archive = async (name) => {
			await row(name)
				.getByRole("button", { name: "Archive", exact: true })
				.click();
			await dialog
				.getByRole("button", { name: "Archive", exact: true })
				.click();
		};
		await open(kubernetes);
		await archive("Engineering");
		await expect(dialog).toContainText("Remove workspaces");
		await snap("kubernetes-blocked");
		await dialog.getByRole("button", { name: "Cancel" }).click();
		await tab.click();
		await archive("Product Design");
		await expect(dialog).toHaveCount(0);
		await expect(row("Product Design")).toHaveCount(0);
		await open(standalone);
		await archive("Engineering");
		await expect(dialog).toHaveCount(0);
		await expect(row("Engineering")).toHaveCount(0);
		for (const [label, origin] of [
			["kubernetes", kubernetes],
			["standalone", standalone],
		]) {
			await open(origin);
			await page.getByRole("tab", { name: "Archived", exact: true }).click();
			await expect(row("Product Design")).toBeVisible();
			await expect(
				page.getByText("Engineering", { exact: true }),
			).toBeVisible();
			await snap(label + "-archived");
			await page
				.getByRole("tab", { name: "Organizations", exact: true })
				.click();
			await button("Add organization").click();
			await dialog.getByLabel("ID", { exact: true }).fill("engineering");
			await dialog.getByLabel("Name", { exact: true }).fill("New");
			await dialog.getByRole("button", { name: "Save", exact: true }).click();
			await expect(dialog).toContainText(
				"Archived organization IDs cannot be reused",
			);
			await snap(label + "-reserved");
		}
		// Both management paths operate on one directory, with real writes and generation checks.
		await open(standalone);
		const change = async (change, status = 200) => {
			const actual = await page.evaluate(async (body) => {
				const path = "/api/config/access";
				const { generation } = await (await fetch(path)).json();
				return (
					await fetch(path + "?waitForReload=true", {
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
					})
				).status;
			}, change);
			expect(actual, change.action).toBe(status);
		};
		const organization = "north",
			user = "dev";
		for (const id of [user, "owner", "analyst"])
			await change({ action: "saveUser", value: { id, name: id } });
		const north = {
			id: organization,
			name: "North",
			admins: ["owner"],
			members: [user, "analyst"],
			allowedModels: [],
		};
		await change({ action: "saveOrganization", value: north });
		for (const workspace of ["design", "research"]) {
			await change({
				action: "saveWorkspace",
				value: {
					organization,
					id: workspace,
					name: workspace,
					allowedModels: [],
				},
			});
			await change({
				action: "saveBinding",
				value: {
					scope: { organization, workspace, user },
					role: "developer",
					allowedModels: [],
				},
			});
		}
		await change({
			action: "saveGroup",
			value: {
				organization,
				id: "staff",
				kind: "group",
				name: "Staff",
				members: ["analyst"],
				grants: [{ workspace: "design", role: "viewer", allowedModels: [] }],
			},
		});
		await change(
			{ action: "saveOrganization", value: { ...north, members: ["analyst"] } },
			422,
		);
		await change(
			{ action: "saveOrganization", value: { ...north, admins: [] } },
			422,
		);
		const modes = [
			["standalone", standalone],
			["kubernetes", kubernetes],
		];
		const memberships = async (origin) => {
			await open(origin);
			await page.getByRole("tab", { name: "Memberships", exact: true }).click();
			await expect(row("north / research / dev")).toContainText("Developer");
			const analyst = row("north / design / analyst");
			await expect(analyst).toContainText("Inherited from group");
			await expect(analyst.getByRole("button", { name: "Remove" })).toHaveCount(
				0,
			);
		};
		for (const [label, origin] of modes) {
			await memberships(origin);
			await snap(label + "-members");
			await row("north / design / dev")
				.getByRole("button", { name: "Remove" })
				.click();
			await expect(dialog).toContainText(
				"Revoke any keys in this workspace first",
			);
			await snap(label + "-impact");
		}
		await dialog.getByRole("button", { name: "Remove", exact: true }).click();
		await expect(dialog).toHaveCount(0);
		for (const [label, origin] of modes) {
			await memberships(origin);
			await expect(row("north / design / dev")).toHaveCount(0);
			await snap(label + "-removed");
		}
		const memberStatus = async () =>
			(await page.request.get(member + "/api/config/access")).status();
		expect(await memberStatus()).toBe(200);
		const lifecycle = async (action) => {
			for (const [label, origin] of modes) {
				await open(origin);
				await page.getByRole("tab", { name: "Users", exact: true }).click();
				const developer = row("dev");
				await developer
					.getByRole("button", { name: action, exact: true })
					.click();
				await expect(dialog).toContainText("externally managed credentials");
				await expect(dialog).toContainText("research");
				await snap(label + "-" + action.toLowerCase());
			}
			await dialog.getByRole("button", { name: action, exact: true }).click();
			await expect(dialog).toHaveCount(0);
		};
		await lifecycle("Suspend");
		expect(await memberStatus()).toBe(403);
		await lifecycle("Resume");
		expect(await memberStatus()).toBe(403);
		for (const [label, origin] of modes) {
			await open(origin);
			await page.getByRole("tab", { name: "Users", exact: true }).click();
			await expect(row("dev")).toContainText("Active");
			await snap(label + "-resumed");
		}
		const syncSource = "sync-north";
		await change({
			action: "saveOrganization",
			value: { ...north, provisioner: syncSource },
		});
		const stage = async (batch, offset, total, subjects) => {
			const endpoint = provisioner + "/api/config/access";
			const users = subjects.map(([userName, displayName]) => ({
				userName,
				displayName,
				active: true,
			}));
			const { generation } = await (await page.request.get(endpoint)).json();
			const res = await page.request.put(endpoint, {
				headers: {
					"If-Match": String(generation),
					"X-Requested-With": "agentgateway",
					"X-Agentgateway-Expected-Subject": encodeURIComponent(
						JSON.stringify(syncSource),
					),
				},
				data: {
					action: "stageSync",
					value: {
						organization,
						batch,
						offset,
						total,
						users,
						full: true,
						complete: offset + users.length === total,
					},
				},
			});
			expect(res.status()).toBe(200);
		};
		const preview = async (name, message) => {
			for (const [label, origin] of modes) {
				await open(origin);
				await page.getByRole("tab", { name: "IdP sync", exact: true }).click();
				await expect(
					page.getByText(message, { exact: false }).first(),
				).toBeVisible();
				await snap(label + "-sync-" + name);
			}
		};
		const applyBatch = async () => {
			await button("Apply batch").click();
			await dialog
				.getByRole("button", { name: "Apply batch", exact: true })
				.click();
			await expect(dialog).toHaveCount(0);
			await expect(page.getByText("Applied", { exact: true })).toBeVisible();
		};
		await stage(1, 0, 2, [
			["u10", "Jordan Lee"],
			["u20", "Taylor Wu"],
		]);
		await open(kubernetes);
		await page.getByRole("tab", { name: "IdP sync", exact: true }).click();
		await applyBatch();
		await change({
			action: "saveUser",
			value: { id: "u30", name: "Local profile" },
		});
		await stage(2, 0, 2, [["u10", "Jordan Lin"]]);
		await preview("partial", "resume at offset 1");
		await stage(2, 1, 2, [["u30", "Morgan Davis"]]);
		await preview("conflict", "Existing local or external account");
		await expect(button("Apply batch")).toHaveCount(0);
		await change({ action: "removeUser", id: "u30" });
		await button("Retry preview").click();
		await expect(button("Apply batch")).toBeVisible();
		await preview("ready", "Ready for review");
		await expect(row("u20")).toContainText("Deactivate");
		await applyBatch();
		await preview("applied", "Batch 2 · 3 changes");
		expect(errors).toEqual([]);
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e.message.slice(0, 550));
	process.exitCode = 1;
});
