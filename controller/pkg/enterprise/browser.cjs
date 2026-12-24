const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");

async function run() {
	const browser = await chromium.launch();
	const page = await browser.newPage({
		viewport: { width: 1360, height: 1000 },
	});
	const errors = [];
	page.on("response", (response) => {
		if (
			new URL(response.url()).pathname.startsWith("/api/") &&
			response.status() >= 400
		)
			errors.push(response.status() + " " + new URL(response.url()).pathname);
	});
	page.setDefaultTimeout(12000);
	page.on("pageerror", (err) => errors.push(err.message));
	page.on("console", (m) => {
		if (m.type() === "error") console.error(m.text());
	});
	const by = (role, name) => page.getByRole(role, { name, exact: true });
	const click = (name) => by("button", name).click();
	const row = (text) => page.getByRole("row").filter({ hasText: text });
	const field = (name) => page.getByLabel(name, { exact: true });
	const nav = page.getByRole("navigation", { name: "Primary" });
	const open = (name) => nav.getByRole("link", { name, exact: true }).click();
	const snap = async (name) => {
		if (!process.env.AGW_SCREENSHOTS) return;
		await page.evaluate(() => document.fonts.ready);
		await page.mouse.move(0, 0);
		await page.screenshot({
			path: path.join(process.env.AGW_SCREENSHOTS, name + ".png"),
			mask: [
				page.locator(".user-menu"),
				page
					.locator(".settings-content .ant-descriptions-item")
					.filter({ hasText: /^(Account|Namespace)/ })
					.locator(".ant-descriptions-item-content"),
			],
			maskColor: "#c6cbd8",
			animations: "disabled",
			fullPage: true,
		});
	};
	const verifyConsole = async (url, folder) => {
		await page.goto(url);
		await expect(by("heading", "Gateway Overview")).toBeVisible();
		await expect(page.locator(".inventory-count").first()).toContainText("1");
		await expect(
			page.locator(".inventory-count").filter({ hasText: "…" }),
		).toHaveCount(0);
		const links = await nav
			.getByRole("link")
			.evaluateAll((links) => links.map((a) => [a.textContent, a.pathname]));
		expect(links.map(([label]) => label)).toEqual([
			"Dashboard",
			"Playground",
			...(folder === "standalone" ? ["Tracing", "Analytics"] : []),
			"Cost Management",
			...(folder === "standalone" ? ["Dimensions"] : []),
			...(folder === "standalone" ? ["Virtual Keys"] : []),
			"Gateways",
			"Routes",
			"Destinations",
			"Models",
			"Policies",
			...(folder === "standalone"
				? ["Providers", "LLM Policies", "Guardrails", "Set up MCP"]
				: []),
			"Users & roles",
			...(folder === "standalone" ? ["Audit log", "Authentication"] : []),
			...(folder === "kubernetes" ? ["Role bindings"] : []),
			"Client Setup",
			...(folder === "standalone"
				? ["CEL Playground", "Raw Configuration"]
				: []),
			"Settings",
		]);
		await expect(page.locator("body")).not.toContainText("Loading traffic");
		await expect(row("ingress").first()).toBeVisible();
		await snap(folder + "/dashboard");
		await click("Toggle theme");
		for (const label of ["Gateways", "Routes", "Destinations", "Models"]) {
			await open(label);
			if (label === "Models") await page.reload();
			await expect(by("heading", label)).toBeVisible();
			await expect(page.locator(".ant-spin-spinning")).toHaveCount(0);
			const match = {
				Gateways: "ingress",
				Routes: folder === "kubernetes" ? "chat-provider" : "chat",
				Destinations: "chat-provider",
				Models: folder === "kubernetes" ? "gpt-4o-mini" : "team/fast",
			};
			await expect(row(match[label])).toBeVisible();
			if (folder === "kubernetes" && label === "Models")
				await expect(row("internal-mini")).toBeVisible();
			await snap(folder + "/" + label.toLowerCase());
			if (label === "Gateways") {
				await expect(by("link", "Configure")).toHaveCount(
					folder === "standalone" ? 1 : 0,
				);
				const search = field("Search gateways");
				await search.fill("ingress");
				await click("Collapse sidebar");
				await expect(nav).toBeHidden();
				await expect(by("button", "Expand sidebar")).toBeFocused();
				await snap(folder + "/collapsed");
				await page.setViewportSize({ width: 390, height: 844 });
				await expect(by("button", "Expand sidebar")).toBeHidden();
				await click("Gateways");
				await expect(by("link", "Routes")).toBeVisible();
				await snap(folder + "/mobile-menu");
				await page.keyboard.press("Escape");
				await page.setViewportSize({ width: 1360, height: 1000 });
				await by("button", "Expand sidebar").press("Enter");
				await expect(nav).toBeVisible();
				await expect(search).toHaveValue("ingress");
				await search.clear();
			}
			if (label === "Destinations") {
				await expect(by("link", "Configure")).toHaveCount(0);
				await field("Search destinations").fill("chat-provider");
				await expect(by("cell", "chat")).toBeVisible();
				await click("chat-provider");
				await page.reload();
				await expect(by("heading", "chat-provider")).toBeVisible();
				await expect(row("chat-provider.invalid")).toContainText("443");
				await snap(folder + "/destination-details");
				await by("tab", "Routes").click();
				await expect(by("link", "chat")).toBeVisible();
				await snap(folder + "/destination-routes");
				await click("Back to list");
			}
			if (label === "Gateways") {
				if (folder === "kubernetes")
					await expect(row("ingress")).toContainText("Active");
				await click("ingress");
				await expect(by("link", "chat")).toBeVisible();
				if (folder === "kubernetes")
					await expect(page.getByText("192.0.2.15")).toBeVisible();
				await snap(folder + "/gateway-details");
				await by("tab", "Listeners").click();
				if (folder === "kubernetes")
					await expect(row("public")).toContainText("8081");
				else await expect(row("ingress")).toContainText("17410");
				await snap(folder + "/listeners");
				await click("Back to list");
			}
			if (label === "Routes") {
				await expect(
					page.getByRole("combobox", { name: "Namespace", exact: true }),
				).toHaveCount(folder === "standalone" ? 0 : 1);
				await by("button", "chat").click();
				await expect(page).toHaveURL(/resource=/);
				await page.reload();
				await expect(by("heading", "chat")).toBeVisible();
				await expect(by("link", "ingress")).toBeVisible();
				await snap(folder + "/route-details");
				await by("tab", "Rules").click();
				if (folder === "kubernetes") {
					await expect(row("/chat")).toContainText("Weight 80");
					await expect(row("/chat")).toContainText("Weight 20");
				} else await expect(row("chat-provider")).toBeVisible();
				await snap(folder + "/rules");
				await by("tab", "Destinations").click();
				await expect(by("link", "chat-provider")).toBeVisible();
				if (folder === "kubernetes") {
					await expect(by("link", "fallback")).toHaveCount(0);
					await by("tab", "Gateways").click();
					const gatewayURL = "**/api/config/resources/traffic.gateway";
					await page.route(gatewayURL, (route) =>
						route.fulfill({ json: { resources: [] } }),
					);
					await page.evaluate(() =>
						window.dispatchEvent(new Event("visibilitychange")),
					);
					await expect(by("link", "ingress")).toHaveCount(0, {
						timeout: 13000,
					});
					await page.unroute(gatewayURL);
					await page.evaluate(() =>
						window.dispatchEvent(new Event("visibilitychange")),
					);
					await expect(by("link", "ingress")).toBeVisible({ timeout: 13000 });
				}
				await click("Back to list");
				await expect(by("button", "chat")).toBeVisible();
			}
		}
		await click("Toggle theme");
		for (const [label, title] of [
			["Policies", "Policies"],
			["Playground", "LLM Playground"],
			...(folder === "standalone" ? [["Tracing", "Tracing"]] : []),
			...(folder === "standalone" ? [["Providers", "Providers"]] : []),
			["Client Setup", "Client Setup"],
			["Settings", "UI"],
			["Cost Management", "Cost Management"],
			["Users & roles", "Organizations & access"],
			folder === "standalone"
				? ["Virtual Keys", "API Keys"]
				: ["Role bindings", "Role bindings"],
		]) {
			await open(label);
			await expect(by("heading", title).first()).toBeVisible();
			await expect(page.locator("body")).not.toContainText(
				"Configuration API unavailable",
			);
			if (label === "Settings") {
				const tabs = page
					.getByRole("navigation", { name: "Settings" })
					.getByRole("link");
				await expect(tabs).toHaveText([
					"UI",
					"Client defaults",
					"Observability",
				]);
				await expect(page.locator(".configuration-links")).toHaveCount(0);
				await snap(folder + "/settings-ui");
				await page.setViewportSize({ width: 390, height: 844 });
				await expect(page.locator(".mobile-nav-trigger")).toHaveText(
					"Settings",
				);
				await expect(page.locator(".settings-content")).toBeVisible();
				expect(
					await page
						.locator(".settings-content")
						.evaluate((el) => el.scrollWidth <= el.clientWidth + 1),
				).toBe(true);
				await snap(folder + "/settings-mobile");
				await page.setViewportSize({ width: 1360, height: 1000 });
				await tabs.last().click();
				await expect(by("heading", "Observability")).toBeVisible();
			}
			if (label === "Playground") {
				await expect(page.locator("body")).not.toContainText(
					"Loading LLM configuration",
				);
				await expect(page.locator("body")).not.toContainText(
					"Gateway endpoint unavailable",
				);
			}
			await expect(page.locator(".ant-spin-spinning")).toHaveCount(0);
			await snap(folder + "/" + label.toLowerCase().replace(/[^a-z]+/g, "-"));
			if (
				folder === "kubernetes" &&
				(label === "Playground" || label === "Client Setup")
			) {
				if (label === "Client Setup") await click("curl");
				await by("combobox", "Model").click();
				await expect(
					page.getByRole("option", { name: "internal-mini" }),
				).toHaveCount(0);
				await page.getByRole("option", { name: "gpt-*" }).click();
				await by("combobox", "Specific model").fill("4o-mini");
				if (label === "Client Setup")
					await expect(page.locator(".client-code-block")).toContainText(
						"gpt-4o-mini",
					);
			}
		}
		if (process.env.AGW_SCREENSHOTS)
			require("node:fs").writeFileSync(
				path.join(process.env.AGW_SCREENSHOTS, folder, "routes.json"),
				JSON.stringify(Object.fromEntries(links), null, 2) + "\n",
			);
		return links;
	};
	try {
		const standalone =
			process.env.AGW_STANDALONE_URL &&
			(await verifyConsole(process.env.AGW_STANDALONE_URL, "standalone"));
		const managed = await verifyConsole(process.env.AGW_TEST_URL, "kubernetes");
		// Same links for shared capabilities. Managed inventory has no local editors.
		if (standalone)
			expect(managed.filter(([name]) => name !== "Role bindings")).toEqual(
				standalone.filter(([name]) =>
					managed.some(([label]) => name === label),
				),
			);
		await open("Policies");
		await expect(row("chat")).toContainText("Attached");
		await click("Toggle theme");
		await expect(page.locator("input[type=password]")).toHaveCount(0);
		await snap("policies");
		await row("chat").getByRole("button").click();
		await expect(field("Required role")).toHaveValue("developer");
		await expect(by("button", "Delete")).toHaveCount(0);
		await page.keyboard.press("Escape");
		await click("Toggle theme");
		await by("link", "Role bindings").click();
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
		await open("Users & roles");
		await expect(row("manager")).toHaveCount(3);
		await expect(by("button", "Create grant")).toHaveCount(0);
		await snap("access");
		await page.goto(process.env.AGW_COST_OFF_URL);
		await expect(by("heading", "Gateway Overview")).toBeVisible();
		await expect(row("ingress").first()).toBeVisible();
		for (const name of ["Virtual Keys", "Cost Management"])
			await expect(nav.getByRole("link", { name })).toHaveCount(0);
		await snap("kubernetes/cost-off");
		expect(errors).toEqual([]);

		// Exercise the shared failure view separately from the live API checks.
		await page.route("**/api/runtime", (route) =>
			route.fulfill({ status: 403, body: "No management access" }),
		);
		for (const [folder, url] of [
			["standalone", process.env.AGW_STANDALONE_URL],
			["kubernetes", process.env.AGW_TEST_URL],
		]) {
			if (!url) continue;
			await page.goto(url);
			await expect(page.getByText("Unable to verify access")).toBeVisible();
			await expect(by("heading", "Gateway Overview")).toHaveCount(0);
			await snap(folder + "/denied");
		}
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
