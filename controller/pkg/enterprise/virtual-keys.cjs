const {
	chromium,
	expect,
} = require("../../../ui/node_modules/@playwright/test");
const path = require("node:path");
async function run() {
	const browser = await chromium.launch();
	try {
		const [admin, reader, user] = process.argv.slice(2);
		for (const [mode, url] of [
			["reader", reader + "/ui/"],
			["kubernetes", admin + "/ui/"],
			["self", user + "/ui/"],
			["standalone", process.env.AGW_STANDALONE_URL],
		]) {
			if (!url) continue;
			const page = await browser.newPage({
				viewport: { width: 1280, height: 720 },
			});
			page.setDefaultTimeout(7000);
			const errors = [];
			page.on("pageerror", (e) => errors.push(e.message));
			await page.addInitScript(() => localStorage.setItem("theme", "dark"));
			await page.goto(url + "access/api-keys");
			const by = (role, name) => page.getByRole(role, { name, exact: true });
			const button = (name) => by("button", name);
			const field = (name) => page.getByLabel(name, { exact: true });
			const snap = async (name, mask = []) => {
				if (!process.env.AGW_SCREENSHOTS) return;
				await page.evaluate(() => document.fonts.ready);
				await page.mouse.move(0, 0);
				await page.screenshot({
					path: path.join(
						process.env.AGW_SCREENSHOTS,
						mode,
						"virtual-keys-" + name + ".png",
					),
					animations: "disabled",
					fullPage: true,
					mask,
					maskColor: "#4c3dc1",
				});
			};
			await expect(by("link", "Virtual Keys")).toBeVisible();
			if (mode === "standalone") {
				await expect(
					page.getByRole("cell", { name: /user: carol@example\.com/ }),
				).toBeVisible();
				await snap("list");
				await button("New key").click();
				await field("Name").first().fill("carol-2");
				await snap("create", [
					page.locator('input[name="agw-virtual-api-key"]'),
				]);
				if (process.env.AGW_TEST_DISPOSABLE_KEYS === "1") {
					await button("Save key").click();
					await button("Done").click();
					const item = page.getByRole("row").filter({ hasText: "carol-2" });
					await item.getByLabel("Delete key").click();
					const dialog = page.getByRole("dialog");
					await expect(dialog).toBeVisible();
					await snap("delete");
					await dialog.getByRole("button", { name: "Delete key" }).click();
					await expect(item).toHaveCount(0);
					await expect(dialog).toHaveCount(0);
					await expect(
						page.getByRole("cell", { name: /user: carol@example\.com/ }),
					).toBeVisible();
					await snap("deleted");
				}
				await expect(errors).toEqual([]);
				await page.close();
				continue;
			}
			const create = button("Create Virtual API Key");
			const carol = page
				.getByRole("table")
				.getByText("carol@example.com", { exact: true });
			const dave = page.getByText("dave@example.com", { exact: true });
			await expect(by("heading", "Virtual API Keys")).toBeVisible();
			await expect(carol).toBeVisible();
			await expect(dave).toHaveCount(mode === "self" ? 0 : 1);
			const legacy = page.getByText(/2 keys use an older format/);
			if (mode === "reader") {
				await expect(legacy).toBeVisible();
				await expect(page.getByText(/Contact an administrator/)).toBeVisible();
				await expect(button("Update keys")).toHaveCount(0);
			}
			if (mode === "kubernetes") {
				await expect(legacy).toBeVisible();
				await snap("legacy");
				await button("Update keys").click();
				await expect(legacy).toHaveCount(0);
				await field("Search virtual keys").fill("carol-team");
				await expect(carol).toBeVisible();
				await expect(dave).toHaveCount(0);
				await snap("upgraded");
				await field("Search virtual keys").fill("");
			}

			await snap("list");
			if (mode === "reader") {
				await expect(create).toHaveCount(0);
				await expect(button("Delete carol")).toHaveCount(0);
				await page.close();
				continue;
			}
			const search = field("Search virtual keys");
			await search.fill("engineering");
			await expect(carol).toHaveCount(0);
			await search.fill("");
			await create.click();
			const id = field("Key ID (required)");
			await id.fill("carol");
			await field("Key Set").fill("cost-demo-virtual-keys");
			await field("User").fill("carol@example.com");
			await field("Group").fill("finance");
			await snap("create");
			if (mode === "kubernetes") {
				await create.click();
				await expect(page.getByText(/Key set changed/)).toBeVisible();
				await id.fill("carol-2");
				await button("Add metadata").click();
				await field("Metadata name 1").fill("team");
				await field("Metadata value 1").fill("procurement");
			}
			await create.click();
			const dialog = page.getByRole("dialog");
			await expect(dialog).toBeVisible();
			const value = await dialog.locator("code").innerText();
			if (value.length < 26) throw Error("missing issued key");
			await snap("reveal", [dialog.locator(".key-once")]);
			if (mode === "kubernetes") {
				const path = "**/api/config/virtual-keys";
				await page.route(path, async (route) => {
					const response = await route.fetch();
					const json = await response.json();
					for (const row of json.items)
						if (row.id === "carol-2") row.editable = false;
					await route.fulfill({ response, json });
				});
				await page.evaluate(() =>
					document.dispatchEvent(new Event("visibilitychange")),
				);
				await expect(dialog).toHaveCount(0, { timeout: 13000 });
				await expect(button("Delete carol-2")).toHaveCount(0);
				await page.unroute(path);
				await button("Key actions").click();
				await page.getByText("Refresh", { exact: true }).click();
				await expect(button("Delete carol-2")).toBeVisible();
			} else await button("Done").click();
			await expect(dialog).toHaveCount(0);
			await page.reload();
			const del =
				mode === "self"
					? page.getByRole("button", { name: /^Delete self-.*-carol$/ })
					: button("Delete carol-2");
			await expect(del).toBeVisible();
			if (
				await page.evaluate(
					(v) =>
						[
							document.body.innerHTML,
							JSON.stringify(localStorage),
							JSON.stringify(sessionStorage),
						].some((s) => s.includes(v)),
					value,
				)
			)
				throw Error("key retained");
			if (mode === "kubernetes") await search.fill("procurement");
			await del.click();
			await expect(button("Delete")).toBeVisible();
			await snap("delete");
			await button("Delete").click();
			await expect(del).toHaveCount(0);
			await search.fill("");
			await expect(carol).toHaveCount(1);
			await snap("deleted");
			await page.route("**/api/config/virtual-keys", (route) =>
				route.fulfill({ status: 403 }),
			);
			await button("Key actions").click();
			await page.getByText("Refresh", { exact: true }).click();
			await expect(page.getByText("Access unavailable")).toBeVisible();
			await expect(carol).toHaveCount(0);
			await expect(create).toHaveCount(0);
			await expect(errors).toEqual([]);
			await page.close();
		}
	} finally {
		await browser.close();
	}
}
run().catch((e) => {
	console.error(e);
	process.exitCode = 1;
});
