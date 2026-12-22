const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");
async function run() {
	const [off, origin] = process.argv.slice(2);
	const browser = await chromium.launch();
	try {
		const page = await browser.newPage({
			viewport: { width: 1440, height: 900 },
			locale: "en-US",
			timezoneId: "UTC",
		});
		await page.addInitScript(() => localStorage.setItem("theme", "dark"));
		const errors = [];
		page.on("pageerror", () => errors.push("page error"));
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
		const link = page.getByRole("link", { name: "Connectors", exact: true });
		if (process.env.AGW_STANDALONE_URL) {
			await page.goto(process.env.AGW_STANDALONE_URL + "connectors");
			await expect(page.getByText("Connectors are not enabled")).toBeVisible();
			await expect(link).toHaveCount(0);
			await snap("standalone-connectors");
			await page.goto(process.env.AGW_STANDALONE_URL + "llm/playground");
			await expect(page.getByText("The route requested authorization")).toHaveCount(0);
			await expect(link).toHaveCount(0);
			await snap("standalone-playground");
		}
		await page.goto(off + "/ui/connectors");
		await expect(page.getByText("Connectors are not enabled")).toBeVisible();
		await expect(link).toHaveCount(0);
		await snap("off");
		const url = origin + "/connectors";
		await page.goto(url);
		await expect(link).toBeVisible();
		await expect(page.getByText("Not authorized", { exact: true })).toHaveCount(
			5,
		);
		await snap("list");
		await page
			.getByRole("row", { name: /Jira/ })
			.getByRole("button")
			.first()
			.click();
		await expect(page.getByText("jira", { exact: true })).toBeVisible();
		await snap("detail");
		const audience =
			"solo-connector://enterpriseagentgateway.solo.io/EnterpriseAgentgatewayBackend/ai-platform/wiki-mcp/search";
		await page.goto(
			url + "?audience=" + encodeURIComponent(audience) + "&status=authorized",
		);
		const selected = page.locator(".connector-selected");
		await expect(selected).toHaveCount(1);
		await expect(selected).toHaveAttribute("data-row-key", audience);
		await expect(selected).toContainText("Not authorized");
		await snap("deeplink");
		const targets = "**/api/connectors/v1/targets";
		const grants = "**/api/connectors/v1/grants";
		const github = {
			audience: audience.replace("wiki-mcp/search", "dev-tools/github"),
			target: { section: "github" },
			status: "authorized",
			last_used_at: "2026-11-02T16:43:58Z",
			expiry: {
				reauthorize_by: null,
				grant: {
					expires_at: "2099-12-02T16:43:58Z",
					idle_deadline: "2099-11-07T16:43:58Z",
				},
				access_token: {
					expires_at: "2099-11-02T17:43:58Z",
					raw: "never-display-this",
				},
				refresh_token: { present: true, expires_at: null },
			},
		};
		await page.route(grants, (route) => route.fulfill({ json: [github] }));
		await page.route(targets, async (route) => {
			const res = await route.fetch();
			const json = await res.json();
			json[0].grant.status = "authorized";
			await route.fulfill({ json });
		});
		await page.goto(
			url +
				"?audience=" +
				encodeURIComponent(
					audience.replace("wiki-mcp/search", "dev-tools/github"),
				),
		);
		await expect(page.getByRole("row").last()).toContainText(
			"Authorized, expiry unknown",
		);
		await snap("status");
		await page.getByRole("button", { name: "Expand GitHub" }).click();
		await expect(page.getByText(/Provider gave no expiry/)).toContainText(
			"2099",
		);
		await expect(page.getByText("Present, expiry unknown")).toBeVisible();
		await expect(page.getByText("Grant lifetime")).toBeVisible();
		await expect(page.locator("body")).not.toContainText("never-display-this");
		await expect(page.getByText("Connected. GitHub didn't say when it ends.")).toBeVisible();
		await expect(page.getByText(/Provider gave no expiry/)).toContainText("(idle timeout)");
		await snap("authorized");
		await page.route(grants, (route) =>
			route.fulfill({
				json: [
					{ ...github, status: "revoked" },
					{ audience, status: "stale", target: { section: "search" } },
					{
						audience: audience.replace("search", "pages"),
						status: "unreadable",
						target: { section: "pages" },
					},
					{
						audience: "removed",
						status: "orphaned",
						target: { section: "old" },
					},
				],
			}),
		);
		await page.reload();
		await expect(page.getByText("Needs re-authorization")).toBeVisible();
		await expect(
			page.getByText("Unavailable: encryption key removed"),
		).toBeVisible();
		await expect(page.getByText("Removed by an admin: old.")).toBeVisible();
		await expect(selected).toContainText("Not authorized");
		await expect(
			selected.getByRole("button", { name: "Connect", exact: true }),
		).toBeDisabled();
		await snap("revoked");
		await page.unroute(grants);
		await page.route(targets, (route) => route.fulfill({ status: 401 }));
		await page.reload();
		await expect(page.getByText("Connector status unavailable")).toBeVisible();
		await expect(page.getByText("Authorized, expiry unknown")).toHaveCount(0);
		await snap("failure");
		await page.unroute(targets);
		await page.getByRole("button", { name: "Retry" }).click();
		await expect(page.getByText("Not authorized", { exact: true })).toHaveCount(
			5,
		);
		await page.route(targets, (route) => route.fulfill({ json: [] }));
		await page.reload();
		await expect(page.getByText("No connectors yet")).toBeVisible();
		await snap("empty");
		await page.unroute(targets);
		await page.unroute(grants);
		await virtualMcp(page, url, targets, grants, snap);
		expect(errors).toEqual([]);
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});

// Fixed UTC clock and separate grants for the two targets in the virtual MCP guide.
async function virtualMcp(page, url, targets, grants, snap) {
	await page.clock.install({ time: new Date("2026-11-13T13:41:20Z") });
	const rows = ["everything", "fetcher"].map((section, i) => ({
		audience: "solo-connector://enterpriseagentgateway.solo.io/EnterpriseAgentgatewayBackend/ai-platform/team-tools/" + section,
		connector: { displayName: i ? "Website fetcher" : "Everything" },
		target: { namespace: "ai-platform", name: "team-tools", kind: "EnterpriseAgentgatewayBackend", section },
		grant: { status: "authorized" },
	}));
	const until = "2026-11-14T13:41:00Z";
	const data = rows.map(({ audience, target }) => ({
		audience, target, status: "authorized", last_used_at: "2026-11-13T13:41:00Z",
		expiry: {
			reauthorize_by: until,
			grant: { expires_at: "2026-12-13T13:41:00Z", idle_deadline: "2026-11-18T13:41:00Z" },
			access_token: { expires_at: "2026-11-13T13:46:00Z" },
			refresh_token: { present: true, expires_at: until },
		},
	}));
	await page.route(targets, (r) => r.fulfill({ json: rows }));
	await page.route(grants, (r) => r.fulfill({ json: data }));
	await page.goto(url);
	await expect(page.getByText("less than a minute ago")).toHaveCount(2);
	await expect(page.getByText("Authorized until Nov 14, 2026", { exact: true })).toHaveCount(2);
	await snap("vmcp");
	for (const row of rows)
		await page.getByRole("button", { name: "Expand " + row.connector.displayName }).click();
	await expect(page.getByText("Connected until Nov 14.")).toHaveCount(2);
	await expect(page.getByText(/1:41 PM, refresh token expiry/)).toHaveCount(2);
	await snap("vmcp-detail");
	// Identical responses must still advance Last used on the next poll.
	await page.clock.fastForward(61000);
	await expect(page.getByText("1 minute ago", { exact: true })).toHaveCount(2);
	data[1].expiry.reauthorize_by = "2026-11-13T13:40:00Z";
	await page.reload();
	await expect(page.getByRole("row", { name: /Website fetcher/ })).toContainText("Expired");
	await expect(page.getByRole("row", { name: /Everything/ })).toContainText("Authorized until Nov 14");
	await snap("vmcp-expired");
}
