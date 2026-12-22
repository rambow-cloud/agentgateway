const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");
async function run() {
	const browser = await chromium.launch();
	try {
		const page = await browser.newPage({
			viewport: { width: 1360, height: 1000 },
		});
		await page.addInitScript(() => localStorage.setItem("theme", "dark"));
		const snap = async (name) => {
			await expect(page.locator("body")).not.toContainText(
				/private-node|openai-secret|private-status/,
			);
			if (!process.env.AGW_SCREENSHOTS) return;
			await page.mouse.move(0, 0);
			await page.evaluate(() => document.fonts.ready);
			await page.screenshot({
				path: path.join(process.env.AGW_SCREENSHOTS, name + ".png"),
				animations: "disabled",
				fullPage: true,
			});
		};
		const cell = (text) => page.getByRole("cell", { name: text, exact: true });
		const button = (name) => page.getByRole("button", { name, exact: true });
		await page.goto(process.argv[2] + "/ui/inventory/destinations");
		await expect(button("chat")).toHaveCount(3);
		await expect(cell("Partial")).toBeVisible();
		await expect(cell("No endpoints")).toBeVisible();
		await snap("destinations");
		await button("empty").click();
		await expect(page.getByText("No explicit endpoints")).toBeVisible();
		await snap("no-endpoints");
		await button("Back to list").click();
		await page
			.getByRole("textbox", { name: "Search destinations" })
			.fill("chat");
		await expect(button("empty")).toHaveCount(0);
		const target = (kind) =>
			page
				.getByRole("row")
				.filter({ has: cell(kind) })
				.getByRole("button", { name: "chat" });
		await target("Service").click();
		if (process.env.AGW_TEST_CLICKHOUSE === "1")
			await expect(cell("12.0 ms")).toBeVisible();
		await page.reload();
		await expect(cell("192.0.2.10")).toBeVisible();
		await expect(cell("192.0.2.11")).toBeVisible();
		await expect(cell("No")).toBeVisible();
		await expect(page.getByText("RefNotPermitted")).toBeVisible();
		if (process.env.AGW_TEST_CLICKHOUSE === "1") {
			await expect(cell("12.0 ms")).toBeVisible();
			await expect(page.getByText("1.0%", { exact: true })).toBeVisible();
			await button("15m").click();
			await expect(cell("12.0 ms")).toBeVisible();
		}
		await snap("service");
		await page.getByLabel("Search routes").fill("denied");
		await expect(page.getByRole("link", { name: "chat-route" })).toHaveCount(0);
		await expect(
			page.getByRole("link", { name: "denied-route" }),
		).toBeVisible();
		await button("View JSON").click();
		await expect(page.getByRole("dialog")).not.toContainText("private-node");
		await expect(page.getByRole("dialog")).toContainText("192.0.2.11");
		await snap("inventory-json");
		await page.keyboard.press("Escape");
		await button("Back to list").click();
		await target("EnterpriseAgentgatewayBackend").click();
		await expect(cell("chat.example.test")).toBeVisible();
		await expect(cell("192.0.2.10")).toHaveCount(0);
		await snap("backend");
		await page.goto(process.argv[2] + "/ui/inventory/models");
		await expect(cell("gpt-*")).toBeVisible();
		await expect(button("gpt-5.4-nano")).toBeVisible();
		await snap("models");
		await page.getByRole("textbox", { name: "Search models" }).fill("#tls");
		await expect(cell("gpt-*")).toHaveCount(0);
		await button("gpt-5.4-nano").click();
		await expect(page.getByText("https://api.openai.com/v1")).toBeVisible();
		await expect(cell("BackendNotFound")).toBeVisible();
		await expect(cell("http")).toBeVisible();
		await expect(cell("tls")).toBeVisible();
		await snap("listeners");
		await page.goto(process.argv[2] + "/ui/inventory/gateways");
		await button("chat").click();
		const peer = page.getByRole("link", { name: "chat-route" });
		await expect(peer).toBeVisible();
		if (process.env.AGW_TEST_CLICKHOUSE === "1") {
			const totals = page.locator(".route-metrics").first();
			await expect(totals).toContainText("99");
			await expect(totals).toContainText("0.0%");
			await expect(cell("12.0 ms")).toBeVisible();
			await expect(page.locator(".route-metrics .recharts-surface")).toHaveCount(3);
			await snap("gateway-trends");
			const plot = page.locator(".route-metrics .recharts-surface").first();
			const points = plot.locator(".recharts-area-dot");
			const count = await points.count();
			const box = await plot.boundingBox();
			const move = (x) => page.mouse.move(box.x + x * box.width, box.y + 60, { steps: 8 });
			const zoom = async (from, to) => {
				await move(from);
				await page.mouse.down();
				await move(to);
				await page.mouse.up();
			};
			await zoom(0.86, 0.56);
			await expect(button("Reset zoom")).toBeVisible();
			await expect.poll(() => points.count()).toBeLessThan(count);
			expect(await points.count()).toBeGreaterThan(1);
			await expect(totals).toContainText("99");
			await snap("gateway-zoom");
			await plot.dblclick();
			await expect(button("Reset zoom")).toHaveCount(0);
			await expect(points).toHaveCount(count);
			await zoom(0.53, 0.84);
			await button("Reset zoom").click();
			await expect(points).toHaveCount(count);
		} else {
			await expect(page.locator(".route-metrics")).toHaveCount(0);
			await snap("gateway-no-telemetry");
		}
		await page.getByLabel("Search routes").fill("missing");
		await expect(peer).toHaveCount(0);
		await page.getByLabel("Search routes").fill("/chat");
		await expect(peer).toBeVisible();
		await button("View JSON").click();
		await expect(page.getByRole("dialog")).toContainText("agentgateway-system");
		await snap("gateway-json");
		await page.keyboard.press("Escape");
		if (process.env.AGW_TEST_CLICKHOUSE === "1") {
			const url = "**/api/config/resources/traffic.route";
			await page.route(url, async (r) => {
				const response = await r.fetch();
				const json = await response.json();
				const sample = json.resources.find((r) => r.namespace === "agentgateway-system");
				json.resources = Array.from({ length: 201 }, (_, i) => ({
					...sample, id: "route-" + i, uid: String(i),
				}));
				await r.fulfill({ response, json });
			});
			await page.reload();
			await expect(page.getByText(/more than 200 active routes/)).toBeVisible();
			await expect(page.locator(".route-metrics")).toHaveCount(0);
			await snap("gateway-limit");
			await page.unroute(url);
		}
		await page.goto(process.argv[2] + "/ui/inventory/routes");
		const row = (ns) =>
			page.getByRole("row").filter({ has: cell(ns) }).filter({ has: button("chat-route") });
		await expect(row("agentgateway-system")).toBeVisible();
		if (process.env.AGW_TEST_CLICKHOUSE === "1") {
			await expect(row("agentgateway-system")).toContainText("12.0 ms");
			await expect(row("team-a")).toContainText("27.0 ms");
			await expect(page.getByRole("row").filter({ has: button("denied-route") })).toContainText("—");
			await snap("routes-latency");
			await row("agentgateway-system").getByRole("button", { name: "chat-route" }).click();
			const charts = page.locator(".route-metrics");
			await expect(charts.first()).toContainText("1.0%");
			await expect(charts.first()).toContainText("100");
			await expect(charts.first()).toContainText("12.0 ms");
			await expect(charts.first()).not.toContainText("27.0 ms");
			await expect(page.locator(".route-metrics .recharts-surface")).toHaveCount(3);
			await expect(page.locator(".route-metrics .recharts-area-dot").first()).toBeVisible();
			await snap("route-trends");
			await button("View JSON").click();
			await expect(page.getByRole("dialog")).toContainText("PathPrefix");
			await snap("route-json");
			await page.keyboard.press("Escape");
			await button("15m").click();
			await expect(charts.first()).toContainText("12.0 ms");
			await page.route("**/api/inventory/route-stats", (r) => r.fulfill({ status: 403 }));
			await button("Refresh route statistics").click();
			await expect(page.getByText("Trace storage unavailable.")).toBeVisible();
			await expect(charts.first()).not.toContainText("12.0 ms");
			await snap("route-unavailable");
		} else {
			await expect(row("agentgateway-system")).toContainText("—");
			await snap("routes-no-telemetry");
		}
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
