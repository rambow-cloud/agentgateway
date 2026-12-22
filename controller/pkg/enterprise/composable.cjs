const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const { loadAll } = require("../../../ui/node_modules/js-yaml");
const path = require("node:path");
const fs = require("node:fs");
const sample = "../../../ui/tests/composable/petstore";
const expected = loadAll(fs.readFileSync(sample + ".yaml", "utf8"));
const raw = fs.readFileSync(sample + ".json", "utf8");
async function run() {
	const browser = await chromium.launch();
	try {
		const page = await browser.newPage({
			viewport: { width: 1440, height: 900 },
		});
		page.setDefaultTimeout(7500);
		const errors = [],
			writes = [],
			rpc = [];
		page.on("pageerror", (e) => errors.push(e.message));
		page.on("request", (r) => {
			if (
				new URL(r.url()).pathname === "/api/playground/mcp" &&
				r.method() === "POST"
			) {
				rpc.push(r.postDataJSON().method);
				return;
			}
			if (["POST", "PUT", "PATCH", "DELETE"].includes(r.method()))
				writes.push(r.url());
		});
		await page.addInitScript(() => localStorage.setItem("theme", "dark"));
		const button = (name) => page.getByRole("button", { name, exact: true });
		const link = page.getByRole("link", {
			name: "Composable MCP",
			exact: true,
		});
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
		if (process.env.AGW_STANDALONE_URL) {
			await page.goto(process.env.AGW_STANDALONE_URL + "composable-mcp");
			await expect(
				page.getByText("Composable MCP requires Kubernetes inventory access."),
			).toBeVisible();
			await expect(link).toHaveCount(0);
			await snap("standalone");
		}
		await checkConnectorHints(page, process.argv[4], button, snap);
		const connect = ["initialize", "notifications/initialized", "tools/list"];
		expect(rpc.splice(0)).toEqual([
			...connect, "tools/call", "tools/call", ...connect, "tools/call", ...connect,
		]);
		for (const [index, origin] of process.argv.slice(2, 4).entries()) {
			try {
				await page.goto(origin + "/ui/composable-mcp");
				await expect(link).toBeVisible();
				const proceed = button("Continue");
				const yaml = page.locator(".compose-wizard pre");
				if (!index) {
					await page.getByText("YAML Editor", { exact: true }).click();
					await page.locator("textarea").fill("invalid: [");
					await expect(proceed).toBeDisabled();
					await page.locator("textarea").fill(raw);
					await expect(proceed).toBeEnabled();
					await page.getByText("URL Fetch", { exact: true }).click();
					const remote = "https://spec.example.test/petstore.json";
					await page.context().addCookies([
						{
							url: remote,
							name: "sample",
							value: "private",
							secure: true,
							sameSite: "None",
						},
					]);
					let requestHeaders;
					await page.route(remote, async (r) => {
						requestHeaders = await r.request().allHeaders();
						await r.fulfill({
							headers: { "Access-Control-Allow-Origin": "*" },
							body: raw,
						});
					});
					await page.getByLabel("OpenAPI URL").fill(remote);
					await button("Fetch").click();
					await expect(proceed).toBeEnabled();
					for (const name of ["authorization", "cookie", "referer"])
						expect(requestHeaders[name]).toBeUndefined();
					await page.getByText("File Upload", { exact: true }).click();
				}
				await page
					.locator('input[type="file"]')
					.setInputFiles(sample + ".json");
				await expect(page.getByText(/2 operations found/)).toBeVisible();
				if (!index) await snap("import");
				await proceed.click();
				await button("Select none").click();
				await expect(proceed).toBeDisabled();
				await button("Select all").click();
				if (!index) await snap("compose");
				await proceed.click();
				await expect(yaml).toContainText("petstore-upstream");
				expect(loadAll(await yaml.innerText())).toEqual(expected.slice(0, 2));
				const [file] = await Promise.all([
					page.waitForEvent("download"),
					button("Download").click(),
				]);
				expect(loadAll(fs.readFileSync(await file.path(), "utf8"))).toEqual(
					expected.slice(0, 2),
				);
				const ns = page.getByLabel("MCP & Upstream Namespace");
				await ns.fill("team-b");
				await expect(proceed).toBeDisabled();
				await button("Back").click();
				await proceed.click();
				await expect(ns).toHaveValue("team-b");
				await ns.fill("agentgateway-system");
				await expect(proceed).toBeEnabled();
				if (!index) {
					await snap("deploy");
					const tls = page.getByRole("checkbox", { name: "TLS" });
					await tls.click();
					await expect(proceed).toBeDisabled();
					await tls.click();
					await expect(proceed).toBeEnabled();
					await button("Back").click();
					await page
						.getByRole("checkbox", { name: /Include getPetById/ })
						.click();
					await proceed.click();
					await expect(proceed).toBeDisabled();
					await button("Back").click();
					await button("Select none").click();
					await button("Select all").click();
					await proceed.click();
					await expect(proceed).toBeEnabled();
				}
				await proceed.click();
				await page.locator(".compose-config .ant-select").click();
				await page
					.getByText("agentgateway-system/agentgateway-proxy", { exact: true })
					.last()
					.click();
				await expect(yaml).toContainText("petstore-route-cors");
				expect(loadAll(await yaml.innerText())).toEqual(expected.slice(2));
				const next = page.getByRole("link", { name: "Continue", exact: true });
				const view = page.getByRole("link", { name: "View route" });
				if (index) {
					await expect(
						page.getByText(/Waiting for the route and policy/),
					).toBeVisible();
					await expect(view).toHaveCount(0);
					await expect(next).toHaveCount(0);
					await snap("restricted");
				} else {
					await expect(view).toBeVisible();
					await snap("expose");
					const gatewayURL = "**/api/config/resources/traffic.gateway";
					await page.route(gatewayURL, (r) => r.fulfill({ status: 403 }));
					await button("Refresh inventory").click();
					await expect(yaml).toHaveCount(0);
					await expect(button("Download")).toHaveCount(0);
					await expect(view).toHaveCount(0);
					await page.unroute(gatewayURL);
					await expect(view).toBeVisible({ timeout: 20000 });
					const inventory = await view.getAttribute("href");
					await next.click();
					await expect(button("Connect")).toBeVisible();
					await snap("playground");
					await page
						.getByPlaceholder("Enter route token if required")
						.fill("inference-only");
					await button("Connect").click();
					await page
						.getByRole("button", { name: /get-pet-by-id_get-pet-by-id/ })
						.click();
					await button("Run Tool").click();
					await expect(
						page.getByText("Provide all required parameters."),
					).toBeVisible();
					await page
						.getByRole("button", { name: /get-inventory_get-inventory/ })
						.click();
					await button("View Expected Schema").click();
					await expect(page.getByRole("dialog")).toContainText("object");
					await page.keyboard.press("Escape");
					await button("Run Tool").click();
					await expect(page.locator(".managed-tools pre")).toContainText("138");
					await snap("playground-test");
					const [download] = await Promise.all([
						page.waitForEvent("download"),
						button("Download response").click(),
					]);
					expect(
						JSON.parse(fs.readFileSync(await download.path(), "utf8")),
					).toEqual({ approved: 138, placed: 85 });
					expect(
						await page.evaluate(() =>
							JSON.stringify([localStorage, sessionStorage, location.href]),
						),
					).not.toMatch(/inference-only|fixture-session/);
					await button("Switch Route").click();
					await page.getByRole("button", { name: /petstore-route/ }).click();
					await expect(
						page.getByPlaceholder("Enter route token if required"),
					).toHaveValue("");
					await checkToolForm(page, button);
					await page.goto(new URL(inventory, origin).href);
					await expect(
						page.getByRole("heading", { name: "petstore-route" }),
					).toBeVisible();
					const shortcut = page.locator('a[href*="playground?mcp="]');
					await expect(shortcut).toBeVisible();
					await snap("mcp-shortcut");
					await shortcut.click();
					await expect(page.getByPlaceholder("Enter route token if required")).toHaveValue("");
					await page.reload();
					await expect(button("Connect")).toBeVisible();
				}
			} catch (e) {
				console.error((await page.locator("body").innerText()).slice(0, 1150));
				throw e;
			}
		}
		expect(errors).toEqual([]);
		expect(writes).toEqual([]);
		expect(rpc).toEqual([
			"initialize",
			"notifications/initialized",
			"tools/list",
			"tools/call",
			"initialize",
			"notifications/initialized",
			"tools/list",
			"tools/call",
			"tools/call",
		]);
	} finally {
		await browser.close();
	}
}
// Reuse one Monaco editor across two tools with identical argument names.
async function checkToolForm(page, button) {
	const calls = [];
	const tools = ["edit-first", "edit-second"].map((name) => ({
		name,
		inputSchema: {
			type: "object",
			properties: {
				count: { type: "integer", enum: [1, 2] },
				enabled: { type: "boolean", enum: [true, false] },
				body: { type: "object" },
			},
			required: ["count", "enabled", "body"],
		},
	}));
	await page.route("**/api/playground/mcp?*", async (route) => {
		const { method, id, params } = route.request().postDataJSON();
		if (method === "notifications/initialized")
			return route.fulfill({ status: 202 });
		if (method === "tools/call") calls.push(params);
		await route.fulfill({
			json: {
				jsonrpc: "2.0",
				id,
				result:
					method === "initialize"
						? { protocolVersion: "2025-03-26", capabilities: { tools: {} } }
						: method === "tools/list"
							? { tools }
							: { content: [] },
			},
		});
	});
	await button("Connect").click();
	await button("edit-first").click();
	const editor = page.locator(".mini-monaco-editor .monaco-editor").first();
	await expect(editor).toBeVisible();
	await button("Run Tool").click();
	await expect(page.getByText("Success", { exact: true })).toBeVisible();
	await button("edit-second").click();
	for (const [name, option] of [
		["count", "2"],
		["enabled", "false"],
	]) {
		const box = page.getByRole("combobox", { name, exact: true });
		await page.locator(".ant-select").filter({ has: box }).click();
		await expect(box).toHaveAttribute("aria-expanded", "true");
		await page
			.locator(".custom-select-menu:visible")
			.getByText(option, { exact: true })
			.click();
	}
	await editor.click();
	await page.keyboard.press("Control+a");
	await page.context().grantPermissions(["clipboard-write", "clipboard-read"]);
	await page.evaluate(() => navigator.clipboard.writeText('{"value":42}'));
	await page.keyboard.press("Control+v");
	await expect(editor.locator(".view-lines")).toHaveText('{"value":42}');
	await page.keyboard.press("Control+Enter");
	await expect(page.getByText("Success", { exact: true })).toBeVisible();
	expect(calls).toEqual([
		{ name: "edit-first", arguments: { count: 1, enabled: true, body: {} } },
		{
			name: "edit-second",
			arguments: { count: 2, enabled: false, body: { value: 42 } },
		},
	]);
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});

async function checkConnectorHints(page, origin, button, snap) {
	const versions = [];
	const collect = (r) => {
		if (new URL(r.url()).pathname === "/api/playground/mcp")
			versions.push(r.headers()["mcp-protocol-version"]);
	};
	page.on("request", collect);
	const backends = "**/api/config/resources/llm.provider?view=destinations";
	let release;
	const block = new Promise((resolve) => { release = resolve; });
	await page.route(backends, async (r) => { await block; await r.continue(); });
	const routes = page.waitForResponse("**/api/config/resources/traffic.route");
	await page.goto(origin + "/ui/llm/playground");
	await (await routes).finished();
	await expect(page.getByText("Loading routes", { exact: true })).toBeVisible();
	await expect(page.getByRole("button", { name: /petstore-route/ })).toHaveCount(0);
	release();
	await page.getByRole("button", { name: /petstore-route.*MCP/ }).click();
	await page.unroute(backends);
	await page.getByPlaceholder("Enter route token if required").fill("inference-only");
	await button("Connect").click();
	const hints = page.getByRole("link", { name: /Petstore · petstore/ });
	await expect(hints).toHaveCount(1);
	await expect(page.locator("body")).not.toContainText(/untrusted.invalid|Untrusted name|Hidden requires/);
	await snap("connector-initialize");
	await page.getByRole("button", { name: /get-inventory_get-inventory/ }).click();
	await button("Run Tool").click();
	await expect(hints).toHaveCount(2);
	await expect(page.locator("body")).not.toContainText("untrusted.invalid");
	await snap("connector-tool");
	const popup = page.waitForEvent("popup");
	await hints.filter({ hasText: "get-pet-by-id" }).click();
	const tab = await popup;
	await expect(tab.locator(".connector-selected")).toHaveCount(1);
	expect(new URL(tab.url()).origin).toBe(origin);
	expect(new URL(tab.url()).searchParams.get("audience")).toMatch(/petstore\/get-pet-by-id$/);
	if (process.env.AGW_SCREENSHOTS) {
		await tab.evaluate(() => document.fonts.ready);
		await tab.screenshot({ path: path.join(process.env.AGW_SCREENSHOTS, "connector-selected.png"), animations: "disabled" });
	}
	await tab.close();
	for (const status of [404, 500]) {
		await page.getByRole("button", { name: /get-inventory_get-inventory/ }).click();
		await button("Run Tool").click();
		await expect(page.getByText(/This MCP session ended/)).toBeVisible();
		await expect(page.getByText("Disconnected", { exact: true })).toBeVisible();
		await expect(button("Run Tool")).toHaveCount(0);
		await expect(hints).toHaveCount(0);
		await expect(page.locator("body")).not.toContainText(/private|fixture-session/);
		await snap("connector-ended-" + status);
		await button("Connect").click();
		await expect(hints).toHaveCount(1);
		await expect(page.getByText(/This MCP session ended/)).toHaveCount(0);
	}
	await snap("connector-reconnected");
	await button("Connection Settings").click();
	await expect(hints).toHaveCount(0);
	page.off("request", collect);
	for (const reply of [{ status: 503 }, { json: { partial: true, resources: [] } }]) {
		await page.route(backends, (r) => r.fulfill(reply));
		await page.reload();
		await expect(page.getByText("Backend inventory incomplete")).toBeVisible();
		await expect(page.getByRole("button", { name: /petstore-route/ })).toHaveCount(0);
		await snap(reply.status ? "connector-unavailable" : "connector-partial");
		await page.unroute(backends);
	}
	const v = "2025-11-25";
	expect(versions).toEqual([undefined, v, v, v, v, undefined, v, v, v, undefined, v, v]);
}
