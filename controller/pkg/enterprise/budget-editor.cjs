const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");

async function test(browser, mode, url) {
	const managed = mode !== "standalone";
	const page = await browser.newPage({
		viewport: { width: 1440, height: 900 },
	});
	const errors = [];
	page.on("pageerror", (e) => errors.push(e.message));
	const button = (name) => page.getByRole("button", { name, exact: true });
	const input = (name) => page.getByRole("textbox", { name, exact: true });
	const row = (name) => page.getByRole("row").filter({ hasText: name });
	const snap = async (name) => {
		if (!process.env.AGW_SCREENSHOTS) return;
		await page.mouse.move(0, 0);
		await page.evaluate(() => document.fonts.ready);
		await page.evaluate(() => window.scrollTo(0, 0));
		await page.screenshot({
			path: path.join(
				process.env.AGW_SCREENSHOTS,
				mode,
				"budget-" + name + ".png",
			),
			fullPage: true,
			animations: "disabled",
		});
	};
	const choose = async (name, value) => {
		const control = page.getByRole("combobox", { name, exact: true });
		await control.press("ArrowDown");
		await page
			.locator(".ant-select-dropdown:visible")
			.getByText(value, { exact: true })
			.last()
			.click({ timeout: 5000 });
	};
	await page.addInitScript(() => localStorage.setItem("theme", "dark"));
	try {
		await page.goto(url + "llm/costs");
		await expect(
			page.getByRole("textbox", { name: "Search budgets" }),
		).toBeVisible();
		if (mode === "currency") {
			const today = new Date().toISOString().slice(0, 10);
			let offline = false;
			let rates = { USD: "1.25", EUR: "1" };
			let date = new Date(Date.now() - 86400000).toISOString().slice(0, 10);
			await page.route("**/api/costs/reference-rates", (route) =>
				route.fulfill(
					offline
						? { status: 503, body: "offline" }
						: { json: { date, rates } },
				),
			);
			await choose("Display currency", "EUR");
			await button("Create Budget").click();
			await input("Budget Name").fill("shared-eur");
			await input("Entry Name").fill("shared-eur");
			await input("Limit amount").fill("0.01");
			await button("Create Budget").click();
			await expect(page.getByText(/at least \$1/)).toBeVisible();
			await snap("below-minimum");
			await input("Limit amount").fill("10");
			await expect(page.getByText("Saves as $13.00 USD")).toBeVisible();
			await snap("preview");
			await button("Create Budget").click();
			await expect(row("shared-eur")).toContainText("EUR 10.40");
			await button("Edit shared-eur").click();
			await expect(input("Limit amount")).toHaveValue("10.40");
			await snap("reopened");
			await choose("Display currency", "USD");
			await expect(input("Limit amount")).toHaveValue("13");
			await button("Save changes").click();
			await expect(row("shared-eur")).toContainText("$13.00");
			const api = await page.request.get(
				new URL("/api/config/resources/llm.budget", url).href,
			);
			const stored = (await api.json()).resources.find(
				(r) => r.id === "shared-eur",
			);
			expect(stored.value.budgets[0].limit).toEqual({
				amount: 13,
				unit: "USD",
			});
			await choose("Display currency", "EUR");
			await button("Edit shared-eur").click();
			const currency = page.getByRole("combobox", { name: "Display currency" });
			date = today;
			rates.USD = "1.10";
			await currency.press("ArrowDown");
			await expect(input("Limit amount")).toHaveValue("11.82");
			await currency.press("Escape");
			await input("Limit amount").fill("10");
			await expect(page.getByText("Saves as $11.00 USD")).toBeVisible();
			await snap("new-rate");
			rates = { USD: "1.10" };
			await currency.press("ArrowDown");
			await expect(input("Limit amount")).toHaveValue("11");
			await currency.press("Escape");
			await button("Cancel").click();
			rates.EUR = "1";
			await choose("Display currency", "EUR");
			offline = true;
			await page
				.getByRole("combobox", { name: "Display currency" })
				.press("ArrowDown");
			await expect(page.getByText("Rates unavailable. Use USD.")).toBeVisible();
			await expect(row("shared-eur")).toContainText("$13.00");
			await snap("offline");
			return;
		}
		if (mode === "finops") {
			await button("Create Budget").click();
			await input("Budget Name").fill("scoped");
			await input("Entry Name").fill("scoped-default");
			await input("Limit amount").fill("25");
			await button("Add subject pair").click();
			await input("Dimension").fill("virtualKey");
			await input("Subject value").fill("*");
			await button("Create Budget").click();
			await button("Edit scoped").click();
			await expect(input("Dimension")).toHaveValue("virtualKey");
			await input("Limit amount").fill("26");
			await button("Save changes").click();
			await expect(row("scoped")).toContainText("$26");
			await button("Edit scoped").click();
			await expect(input("Limit amount")).toHaveValue("26");
			await snap("fine");
			// Substitute the real scoped response for an identity without the grant on the next poll.
			const path = "/api/config/resources/llm.budget";
			await page.route("**" + path, async (route) =>
				route.fulfill({
					response: await page.request.get(process.argv[5] + path),
				}),
			);
			await expect(input("Limit amount")).toHaveCount(0, { timeout: 16000 });
			await expect(page.getByText("No budgets visible")).toBeVisible();
			await snap("revoked");
			return;
		}
		if (mode === "restricted") {
			await expect(button("Create Budget")).toHaveCount(0);
			await expect(row("global")).toContainText("Read-only");
			await snap("reader");
			return;
		}
		const reset = page.locator("time").last();
		const fixed = async (days) => {
			const span = 86400000 * days;
			const end = (Math.floor(Date.now() / span) + 1) * span;
			await expect(reset).toHaveAttribute(
				"datetime",
				new Date(end).toISOString(),
			);
		};
		const create = button(managed ? "Create Budget" : "New budget");
		await create.click();
		if (managed) {
			await input("Budget Name").fill("fleet-daily");
			await input("Entry Name").fill("fleet-daily");
			await input("Limit amount").fill("100");
			await choose("Limit unit", "Tokens");
			await choose("Rolling Resets", "Daily (24 hours)");
			await choose("When exceeded", "BLOCK");
			await fixed(1);
			await snap("daily");
			await choose("Rolling Resets", "Monthly (30 days)");
			await fixed(30);
			await snap("fixed-month");
			await choose("Rolling Resets", "Calendar month");
			await input("Time zone").fill("America/Los_Angeles");
			await expect(reset).toHaveAttribute("datetime", /-01T0[78]:00:00.000Z$/);
			await snap("calendar-month");
			await input("Time zone").fill("America/Nowhere");
			await expect(
				page.getByText(/Unknown time zone. Using UTC/),
			).toBeVisible();
			await expect(reset).toHaveAttribute("datetime", /-01T00:00:00.000Z$/);
			await snap("calendar-utc");
			await button("Cancel").click();
			await create.click();
			await choose("Namespace", "team-a");
			await expect(button("Create Budget")).toBeDisabled();
			await button("View Example Policy").click();
			await expect(page.getByText(/namespace: team-a/)).toBeVisible();
			await snap("policy");
			await button("Close").click();
			await choose("Namespace", "agentgateway-system");
			await input("Budget Name").fill("global");
			await input("Entry Name").fill("global");
			await input("Limit amount").fill("1000000");
			await choose("When exceeded", "BLOCK");
			await snap("global");
			await button("Create Budget").click();
			await expect(row("global")).toBeVisible();
			await create.click();
			await input("Budget Name").fill("per-key-budgets");
		}
		const name = managed ? "per-key-budgets" : "fleet-daily";
		const entry = managed ? "per-key-default" : name;
		await input("Entry Name").fill(entry);
		await input("Limit amount").fill(managed ? "25" : "100");
		if (managed) {
			await choose("Limit unit", "Tokens");
			await choose("Rolling Resets", "Daily (24 hours)");
			await choose("When exceeded", "BLOCK");
			await button("Add subject pair").click();
			await choose("Dimension", "Virtual Key");
			await input("Subject value").fill("*");
			await snap("per-key");
			await button("Add entry").click();
			await input("Entry Name").fill(entry);
			await input("Limit amount").fill("250");
			await button("Create Budget").click();
			await expect(page.getByText("Entry names must be unique.")).toBeVisible();
			await snap("duplicate");
			await input("Entry Name").fill("finance");
			await button("Add subject pair").click();
			await choose("Dimension", "costCenter");
			await input("Subject value").fill("finance");
		} else {
			await fixed(1);
			await snap("daily");
			await input("Rolling window").fill("720h");
			await fixed(30);
			await snap("fixed-month");
			await input("Rolling window").fill("");
			await expect(
				page.getByText("Never resets", { exact: true }),
			).toBeVisible();
			await expect(reset).toHaveCount(0);
			await snap("unbounded");
			await input("Rolling window").fill("24h");
			await fixed(1);
			await expect(
				page.getByRole("combobox", { name: "Display currency" }),
			).toHaveCount(0);
			await choose("Limit unit", "USD");
			await input("Limit amount").fill("0.123456789");
			await snap("exact-usd");
			await choose("Limit unit", "Tokens");
			await input("Limit amount").fill("100");
			await button("View diff").click();
			await expect(page.getByText("Proposed")).toBeVisible();
			await snap("preview");
			await button("Close").last().click();
		}
		await button(managed ? "Create Budget" : "Create budget").click();
		await expect(row(name)).toBeVisible({ timeout: 15000 });
		const list = new URL("/api/config/resources/llm.budget", url).href;
		const read = async () => {
			const resp = await page.request.get(list);
			expect(resp.ok()).toBe(true);
			return (await resp.json()).resources;
		};
		const lookup = async () => (await read()).find((r) => r.id === name);
		const first = await lookup();
		if (managed) {
			expect((await read()).find((r) => r.id === "global").value).toEqual({
				budgets: [
					{
						name: "global",
						limit: { amount: 1000000, unit: "USD" },
						window: { unit: "Month" },
						onBudgetExceeded: "Block",
					},
				],
			});
			expect(first.value.budgets[0]).toEqual({
				name: entry,
				subject: { virtualKey: "*" },
				limit: { amount: 25, unit: "Tokens" },
				window: { unit: "Day" },
				onBudgetExceeded: "Block",
			});
		} else
			expect(first.value).toEqual({
				name,
				limit: { unit: "Tokens", amount: 100 },
				window: { rolling: "24h" },
				onBudgetExceeded: "Block",
			});
		await button("Edit " + name).click();
		await input("Limit amount").fill("110");
		await snap("edit");
		await button("Save changes").click();
		await expect(row(name)).toContainText("110 tokens", { timeout: 15000 });
		const saved = await lookup();
		if (managed) expect(saved.value.budgets[1]).toEqual(first.value.budgets[1]);
		await button("Edit " + name).click();
		await input("Limit amount").fill("120");
		const value = structuredClone(saved.value);
		(managed ? value.budgets[0] : value).limit.amount = 115;
		const updated = await page.request.put(
			list +
				"/" +
				name +
				(managed
					? "?namespace=agentgateway-system&cluster=mgmt-cluster"
					: "?waitForReload=true"),
			{
				headers: {
					"X-Requested-With": "agentgateway",
					"If-Match": saved.resourceVersion,
				},
				data: { value },
			},
		);
		expect(updated.ok(), await updated.text()).toBe(true);
		await button("Save changes").click();
		await expect(button("Reload budgets")).toBeVisible({ timeout: 15000 });
		await expect(input("Limit amount")).toHaveValue("120");
		await snap("conflict");
		await button("Reload budgets").click();
		await expect(row(name)).toContainText("115 tokens");
		await button("Delete " + name).click();
		await expect(button("Delete budget")).toBeVisible();
		await snap("delete");
		await button("Delete budget").click();
		await expect(row(name)).toHaveCount(0, { timeout: 15000 });
		expect(await lookup()).toBeUndefined();
		expect(errors).toEqual([]);
	} catch (e) {
		console.error(
			mode,
			errors,
			(await page.locator("body").innerText()).slice(-1100),
		);
		await snap("failed");
		throw e;
	} finally {
		await page.close();
	}
}
async function run() {
	const browser = await chromium.launch();
	try {
		if (process.env.AGW_STANDALONE_URL)
			await test(browser, "standalone", process.env.AGW_STANDALONE_URL);
		await test(browser, "kubernetes", process.argv[2] + "/ui/");
		await test(browser, "currency", process.argv[2] + "/ui/");
		await test(browser, "restricted", process.argv[3] + "/ui/");
		await test(browser, "finops", process.argv[4] + "/ui/");
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
