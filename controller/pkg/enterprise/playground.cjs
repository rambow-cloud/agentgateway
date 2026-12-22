const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");
async function run() {
	const browser = await chromium.launch();
	try {
		const [url, gateway, off] = process.argv.slice(2);
		for (const [mode, base] of [
			["kubernetes", url + "/ui/"],
			["standalone", process.env.AGW_STANDALONE_URL],
		]) {
			if (!base) continue;
			const page = await browser.newPage({
				viewport: { width: 1360, height: 1000 },
				ignoreHTTPSErrors: true,
			});
			await page.addInitScript(() => localStorage.setItem("theme", "dark"));
			const snap = async (name) => {
				if (!process.env.AGW_SCREENSHOTS) return;
				await page.mouse.move(0, 0);
				await page.screenshot({
					path: path.join(
						process.env.AGW_SCREENSHOTS,
						mode,
						"play-" + name + ".png",
					),
					animations: "disabled",
					fullPage: true,
				});
			};
			const button = (name) => page.getByRole("button", { name, exact: true });
			const prompt = page.getByPlaceholder("Ask a test question...");
			const send = async (text) => {
				await prompt.fill(text);
				await button("Send request").click();
			};
			try {
				if (mode === "kubernetes") {
					await page.goto(off + "/ui/llm/playground");
					await expect(
						page.getByText("Gateway endpoint unavailable"),
					).toBeVisible();
					await snap("disabled");
					await page.goto(off + "/ui/inventory/routes");
					await button("openai").first().click();
					await expect(button("View JSON")).toBeVisible();
					await expect(page.locator('a[href*="playground?"]')).toHaveCount(0);
				}
				await page
					.context()
					.addCookies([{ url: base, name: "ui_session", value: "private" }]);
				const direct = [];
				page.on("request", (req) => {
					if (req.url().startsWith(gateway)) direct.push(req.url());
				});
				if (mode === "kubernetes") {
					await page.goto(base + "inventory/routes");
					const open = async (ns) => {
						await page.getByRole("row").filter({ has: page.getByRole("cell", { name: ns, exact: true }) })
							.getByRole("button", { name: "openai" }).click();
						const shortcut = page.locator('a[href*="playground?chat="]');
						await expect(shortcut).toBeVisible();
						await snap("detail-" + ns);
						await shortcut.click();
						await expect(button("Connect")).toBeVisible();
					};
					await open("team-a");
					await expect(page.getByText("/other/v1/chat/completions", { exact: true })).toBeVisible();
					const stale = new URL(page.url());
					stale.searchParams.set("chat", "unknown:stale:/other/v1/chat/completions");
					await page.goto(stale.href);
					await expect(page.getByText("Route unavailable or changed")).toBeVisible();
					await expect(button("Connect")).toHaveCount(0);
					await snap("stale");
					await page.goto(base + "inventory/routes");
					await open("agentgateway-system");
					await page.getByPlaceholder("Optional Bearer token").fill("inference-only");
					await page.reload();
					await expect(page.getByText("/openai/v1/chat/completions", { exact: true })).toBeVisible();
					await expect(page.getByPlaceholder("Optional Bearer token")).toHaveValue("");
					expect(page.url()).not.toContain("inference-only");
					await snap("reloaded");
					await button("Switch Route").click();
				} else {
					await page.goto(base + "llm/playground");
				}
				const choice = page.getByRole("button", {
					name: /openai.*agentgateway-system/,
				});
				const key = page.getByPlaceholder("Optional Bearer token");
				if (mode === "kubernetes") {
					await expect(choice).toBeVisible();
					await snap("routes");
					await choice.click();
					await expect(button("Connect")).toBeVisible();
					await snap("connect");
					await key.fill("inference-only");
					await button("Connect").click();
				}
				await expect(page.locator(".playground-config-panel")).toContainText(
					"team/fast",
				);
				await page.getByText("Advanced", { exact: true }).click();
				const endpoint = page.locator("details input").last();
				if (mode === "standalone") await endpoint.fill(gateway);
				else await expect(endpoint).not.toBeEditable();
				await expect(endpoint).toHaveValue(gateway);
				await page.getByText("Advanced", { exact: true }).click();
				if (mode === "standalone") await key.fill("inference-only");
				await expect(page.getByText("Loading LLM configuration")).toHaveCount(
					0,
				);
				await expect(
					page.getByRole("heading", { name: "AI Request" }),
				).toBeVisible();
				await expect(
					page.getByRole("heading", { name: "AI Response" }),
				).toBeVisible();
				expect((await prompt.boundingBox()).width).toBeGreaterThan(850);
				await snap("request");
				await send("hello");
				await expect(page.getByText("First", { exact: true })).toBeVisible();
				expect(
					(
						await page
							.locator(".chat-message.assistant .chat-bubble")
							.boundingBox()
					).width,
				).toBeGreaterThan(100);
				await snap("stream");
				await expect(
					page.locator(".chat-bubble").filter({ hasText: "First response" }),
				).toBeVisible();
				await expect(
					page.getByText("12 tokens", { exact: true }),
				).toBeVisible();
				await snap("done");
				const trace = page
					.locator(".message-meta-chips")
					.getByRole("link", { name: "Tracing" });
				if (mode === "standalone" || process.env.AGW_TEST_CLICKHOUSE === "1") {
					const [opened] = await Promise.all([
						page.waitForEvent("popup"),
						trace.click(),
					]);
					await expect(
						opened.getByRole("searchbox", { name: "Search spans" }),
					).toBeVisible();
					await opened.close();
				} else await expect(trace).toHaveCount(0);

				await send("deny");
				await expect(page.getByText(/Inference access denied/)).toBeVisible();
				await expect(page.locator("body")).not.toContainText(
					/private diagnostic|First response/,
				);
				await expect(trace).toHaveCount(0);
				await snap("denied");
				if (mode === "kubernetes") {
					await send("missing");
					await expect(
						page.getByText(/Model unavailable or request rejected/),
					).toBeVisible();
					await snap("missing");
				}
				await send("cancel");
				await expect(page.getByText("First", { exact: true })).toBeVisible();
				await button("Cancel").click();
				await expect(page.getByText("Request cancelled.")).toBeVisible();
				await expect(page.getByText("First", { exact: true })).toHaveCount(0);
				await expect(trace).toHaveCount(0);
				await snap("cancel");
				if (mode === "kubernetes") {
					await page.route("**/api/runtime", async (route) => {
						const original = await route.fetch();
						const json = await original.json();
						json.ui.clientSetup.llm.baseUrl = "https://replacement.invalid";
						await route.fulfill({ json });
					});
					await page.evaluate(() =>
						document.dispatchEvent(new Event("visibilitychange")),
					);
					await expect(choice).toBeVisible({ timeout: 13000 });
					await choice.click();
					await expect(key).toHaveValue("");
					expect(direct).toEqual([]);
					await expect(page.getByText("Request cancelled.")).toHaveCount(0);
				}
			} catch (err) {
				console.error(mode, await page.locator("body").innerText());
				throw err;
			}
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
