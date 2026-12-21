const el = (id) => document.getElementById(id);
const kinds = {
	policies: [
		"Policies",
		"Use the exact name of a local HTTPRoute. Missing roles or budgets deny access.",
		{ roleBindingRef: "engineers", role: "developer", budgetRef: "monthly" },
	],
	roles: [
		"Role bindings",
		"Use the same user ID on all keys for a personal budget. Enter SHA-256 digests only.",
		{
			roles: ["developer"],
			subjects: [{ virtualKey: "alice", user: "alice", keyHash: "sha256:" }],
		},
	],
	budgets: [
		"Budgets",
		"Namespace shares one limit across routes. User gives each subject a separate limit across keys. Create a new budget to change a limit.",
		{
			scope: "Namespace",
			limit: { unit: "Tokens", amount: 100000 },
			reserve: 1000,
			window: { unit: "Month", alignment: "Calendar", timeZone: "UTC" },
			onBudgetExceeded: "Block",
		},
	],
	access: [
		"Management access",
		"Kubernetes RBAC and these grants must both allow a request. Manage these grants through Kubernetes.",
		{},
	],
};
let token = "",
	kind = "policies",
	row = null,
	serial = 0;
const modal = document.querySelector("dialog");
async function api(method, name = "", spec) {
	const headers = {
		Authorization: "Bearer " + token,
		"Content-Type": "application/json",
	};
	if (method === "PUT" || method === "DELETE")
		headers["If-Match"] = row.resourceVersion;
	const response = await fetch(
		"api/" + kind + (name ? "/" + encodeURIComponent(name) : ""),
		{
			method,
			headers,
			body: spec ? JSON.stringify({ spec }) : undefined,
			redirect: "error",
			credentials: "omit",
		},
	);
	if (!response.ok)
		throw Error(
			{
				400: "Invalid specification or local reference.",
				403: "Access denied. Check the token, namespace and both grants.",
				409: "Version conflict. Refresh and check the latest spec.",
			}[response.status] || "Kubernetes API unavailable.",
		);
	return response.json();
}
async function load(next) {
	const id = ++serial;
	kind = next;
	for (const b of document.querySelectorAll("nav button"))
		b.setAttribute("aria-pressed", String(b.dataset.kind === kind));
	el("title").textContent = kinds[kind][0];
	el("help").textContent = kinds[kind][1];
	el("items").replaceChildren();
	el("error").textContent = "";
	el("empty").hidden = true;
	el("new").hidden = kind === "access";
	try {
		const result = await api("GET");
		if (id !== serial) return;
		el("namespace").textContent = result.namespace;
		el("empty").hidden = !!result.items.length;
		for (const item of result.items) {
			const tr = document.createElement("tr");
			const condition = item.status?.conditions?.[0];
			for (const v of [
				item.name,
				item.managed ? "External" : "UI",
				kind === "policies"
					? item.generation === condition?.observedGeneration
						? condition.reason
						: "Pending"
					: "—",
				item.resourceVersion,
			]) {
				const td = document.createElement("td");
				td.textContent = v;
				tr.append(td);
			}
			const button = document.createElement("button");
			button.textContent = item.managed ? "View" : "Manage";
			button.onclick = () => edit(item);
			const cell = document.createElement("td");
			cell.append(button);
			tr.append(cell);
			el("items").append(tr);
		}
	} catch (e) {
		if (id === serial) el("error").textContent = e.message;
	}
}
function edit(item) {
	row = item;
	el("issue").textContent = "";
	el("heading").textContent = kinds[kind][0];
	el("name").disabled = !!row;
	el("name").value = row?.name || "";
	el("spec").value = JSON.stringify(row?.spec || kinds[kind][2], null, 2);
	el("spec").readOnly = !!row && (row.managed || kind === "budgets");
	el("save").hidden = el("spec").readOnly;
	el("remove").hidden = !row || row.managed;
	modal.showModal();
}
async function change(method) {
	el("save").disabled = el("remove").disabled = el("cancel").disabled = true;
	try {
		await api(
			method,
			el("name").value,
			method === "DELETE" ? undefined : JSON.parse(el("spec").value),
		);
		modal.close();
		await load(kind);
	} catch (e) {
		el("issue").textContent = e.message;
	} finally {
		el("save").disabled = el("remove").disabled = el("cancel").disabled = false;
	}
}
el("connect").onsubmit = (e) => {
	e.preventDefault();
	token = el("token").value.trim();
	el("token").value = "";
	el("login").hidden = true;
	el("logout").hidden = el("workspace").hidden = false;
	load(kind);
};
el("logout").onclick = () => {
	token = "";
	location.reload();
};
el("refresh").onclick = () => load(kind);
for (const button of document.querySelectorAll("nav button"))
	button.onclick = () => load(button.dataset.kind);
el("new").onclick = () => edit(null);
el("cancel").onclick = () => modal.close();
el("editor").onsubmit = (e) => {
	e.preventDefault();
	change(row ? "PUT" : "POST");
};
el("remove").onclick = () => {
	const warning =
		kind === "policies" ? " This removes the route protection." : "";
	if (confirm("Delete " + row.name + "?" + warning)) change("DELETE");
};
