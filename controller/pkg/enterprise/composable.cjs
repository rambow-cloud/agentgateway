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
			writes = [];
		page.on("pageerror", (e) => errors.push(e.message));
		page.on("request", (r) => {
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
		for (const [index, origin] of process.argv.slice(2).entries()) {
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
				const view = page.getByRole("link", { name: "View route" });
				if (index) {
					await expect(
						page.getByText(/Waiting for the route and policy/),
					).toBeVisible();
					await expect(view).toHaveCount(0);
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
					await view.click();
					await expect(
						page.getByRole("heading", { name: "petstore-route" }),
					).toBeVisible();
				}
			} catch (e) {
				console.error((await page.locator("body").innerText()).slice(0, 1150));
				throw e;
			}
		}
		expect(errors).toEqual([]);
		expect(writes).toEqual([]);
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
