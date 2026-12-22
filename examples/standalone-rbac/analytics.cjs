const { chromium, expect } = require("../../ui/node_modules/@playwright/test");
const fs = require("node:fs");
const path = require("node:path");

async function check() {
	const { headers, port } = JSON.parse(fs.readFileSync(0, "utf8"));
	const origin = "http://127.0.0.1:" + port;
	const browser = await chromium.launch();
	try {
		const page = await browser.newPage({
			viewport: { width: 1360, height: 1000 },
		});
		await page.addInitScript(() => localStorage.setItem("theme", "dark"));
		page.setDefaultTimeout(9000);
		const errors = [];
		page.on("pageerror", () => errors.push("page error"));
		let user = "alice";
		await page.route("**/*", (r) =>
			new URL(r.request().url()).origin === origin
				? r.continue({
						headers: { ...r.request().headers(), ...headers[user] },
					})
				: r.abort(),
		);
		const snap = async (name) => {
			if (!process.env.AGW_SCREENSHOTS) return;
			await page.mouse.move(0, 0);
			await page.evaluate(() => document.fonts.ready);
			await page.screenshot({
				path: path.join(
					process.env.AGW_SCREENSHOTS,
					user + "-" + name + ".png",
				),
				animations: "disabled",
				fullPage: true,
			});
		};
		const analytics = origin + "/ui/llm/analytics?groupBy=apiKey";
		const exp = page.getByRole("button", { name: "Export", exact: true });
		for (const [actor, key, other, total] of [
			["alice", "client", "separate", 10],
			["bob", "separate", "client", 20],
		]) {
			user = actor;
			await page.goto(analytics + "&apiKey=" + key);
			await expect(exp).toBeEnabled();
			await expect(
				page.locator(".monitoring-card-header").first(),
			).toContainText(total + " tokens");
			await snap("usage");
			await exp.click();
			const pending = page.waitForEvent("download");
			await page.getByText("CSV", { exact: true }).click();
			const download = await pending;
			const csv = fs.readFileSync(await download.path(), "utf8");
			await download.delete();
			const values = csv
				.trim()
				.split("\n")
				.slice(1)
				.map((row) => row.split(","));
			expect(csv.includes(other)).toBe(false);
			expect(values.every((row) => row[1] === key)).toBe(true);
			expect(values.reduce((sum, row) => sum + Number(row[3]), 0)).toBe(total);
			await page.goto(analytics + "&apiKey=" + other);
			await expect(
				page.getByText("No recorded requests", { exact: true }),
			).toBeVisible();
			await expect(exp).toBeDisabled();
			await page.goto(origin + "/ui/llm/logs?view=requests");
			await expect(
				page.getByRole("link", { name: "Analytics", exact: true }),
			).toBeVisible();
			await expect(
				page.getByRole("button", { name: "Settings", exact: true }),
			).toHaveCount(0);
			await expect(
				page.getByText(/team\/fast|gpt-4o-mini/).first(),
			).toBeVisible();
			await snap("logs");
		}
		user = "logreader";
		const stats = "**/api/logs/analytics/summary";
		await page.route(stats, (route) => {
			errors.push("Unexpected analytics query");
			return route.abort();
		});
		await page.goto(origin + "/ui/llm/logs?view=requests");
		await expect(
			page.getByText(/team\/fast|gpt-4o-mini/).first(),
		).toBeVisible();
		await expect(
			page.getByRole("link", { name: "Analytics", exact: true }),
		).toHaveCount(0);
		await page.getByRole("combobox", { name: "Virtual keys" }).click();
		await expect(
			page.getByText("client", { exact: true }).last(),
		).toBeVisible();
		await page.unroute(stats);
		user = "analyst";
		await page.goto(analytics);
		await expect(
			page
				.getByRole("navigation", { name: "Primary" })
				.getByRole("link", { name: "Analytics", exact: true }),
		).toBeVisible();
		await expect(
			page.getByRole("link", { name: "View logs", exact: true }),
		).toHaveCount(0);
		await expect(exp).toBeEnabled();
		// Chart-only boundary fixture. The real CSV and ownership assertions above use PostgreSQL.
		await page.route(stats, (route) => {
			const now = Date.now();
			const buckets = ["Aa", "BB", "unpriced"].map((name, i) => ({
				group: { "agw.api_key.name": name },
				requests: 1,
				totalTokens: 1,
				start: new Date(now - 180000).toISOString(),
				cost: i === 0 ? 1 : 0,
				unpricedRequests: i === 2 ? 1 : 0,
			}));
			return route.fulfill({
				json: {
					buckets,
					groups: buckets,
					bucketSeconds: 300,
					timeRange: {
						from: new Date(now - 3600000).toISOString(),
						to: new Date(now).toISOString(),
					},
				},
			});
		});
		await page.goto(analytics + "&metric=cost");
		const series = page.locator(".dense-chart-legend");
		await expect(series).toContainText("Aa");
		await expect(series).toContainText("BB");
		await expect(series).not.toContainText("unpriced");
		await expect(
			page.getByText("Incomplete cost data", { exact: true }),
		).toBeVisible();
		expect(errors).toEqual([]);
	} finally {
		await browser.close();
	}
}
check().catch((e) => {
	console.error(e.message.split("Call log:")[0].slice(0, 300));
	process.exitCode = 1;
});
