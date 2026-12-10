// smsmcp dashboard. Plain JS, no build step. Every value from the server is
// rendered with textContent, never innerHTML.
"use strict";

const $ = (id) => document.getElementById(id);
const REFRESH_MS = 5000;
let current = null;
let timer = null;
let pairExpiry = 0;

// ---- helpers ----------------------------------------------------------------

function el(tag, props, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") e.className = v;
    else if (k === "text") e.textContent = v;
    else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v);
  }
  for (const c of children.flat()) {
    if (c === null || c === undefined || c === false) continue;
    e.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return e;
}

async function api(path, opts = {}) {
  const init = { method: opts.method || "GET", headers: {}, credentials: "same-origin" };
  if (opts.body !== undefined) {
    init.headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(opts.body);
  }
  const res = await fetch("api/" + path, init);
  let data = {};
  try { data = await res.json(); } catch { /* empty body */ }
  if (res.status === 401 && path !== "login") {
    showLogin();
    throw new Error(data.error || "signed out");
  }
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data;
}

function ago(ms) {
  if (!ms) return "never";
  const s = Math.round((Date.now() - ms) / 1000);
  if (s < 0) return "just now";
  if (s < 60) return s + "s ago";
  if (s < 3600) return Math.floor(s / 60) + "m ago";
  if (s < 86400) return Math.floor(s / 3600) + "h ago";
  return Math.floor(s / 86400) + "d ago";
}

function when(ms) {
  if (!ms) return "";
  const d = new Date(ms);
  const today = new Date().toDateString() === d.toDateString();
  return today ? d.toLocaleTimeString() : d.toLocaleString();
}

function duration(ms) {
  const s = Math.floor(ms / 1000);
  if (s < 3600) return Math.floor(s / 60) + "m";
  if (s < 86400) return Math.floor(s / 3600) + "h " + Math.floor((s % 3600) / 60) + "m";
  return Math.floor(s / 86400) + "d " + Math.floor((s % 86400) / 3600) + "h";
}

const STATUS_TONE = {
  active: "ok", delivered: "ok", sent: "ok", received: "info",
  pending_verification: "warn", queued: "warn", dispatched: "warn", accepted: "info", sending: "info",
  unknown: "bad", failed: "bad", disabled: "",
};
const badge = (s, tone) => el("span", { class: "badge " + (tone ?? STATUS_TONE[s] ?? ""), text: s.replace("_", " ") });

function banner(msg) {
  const b = $("banner");
  b.textContent = msg || "";
  b.classList.toggle("hidden", !msg);
}

function fill(tbody, rows) {
  tbody.replaceChildren(...rows);
}

function copy(text, btn) {
  navigator.clipboard.writeText(text).then(() => {
    const old = btn.textContent;
    btn.textContent = "Copied";
    setTimeout(() => (btn.textContent = old), 1500);
  });
}

function newKey() {
  if (crypto.randomUUID) return crypto.randomUUID();
  const b = crypto.getRandomValues(new Uint8Array(16));
  return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}

// ---- auth -------------------------------------------------------------------

function showLogin() {
  clearInterval(timer);
  $("app").classList.add("hidden");
  $("login").classList.remove("hidden");
  $("login-token").focus();
}

function showApp() {
  $("login").classList.add("hidden");
  $("app").classList.remove("hidden");
  route();
}

$("login-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const err = $("login-error");
  err.classList.add("hidden");
  try {
    await api("login", { method: "POST", body: { token: $("login-token").value } });
    $("login-token").value = "";
    showApp();
  } catch (x) {
    err.textContent = x.message;
    err.classList.remove("hidden");
  }
});

$("logout").addEventListener("click", async () => {
  await api("logout", { method: "POST", body: {} }).catch(() => {});
  showLogin();
});

// ---- routing ----------------------------------------------------------------

const views = { overview, devices, pairing, keys, mcp, messages, webhooks };

function route() {
  const name = location.hash.slice(1) in views ? location.hash.slice(1) : "overview";
  if (name !== current) {
    current = name;
    document.querySelectorAll("[data-section]").forEach((s) => s.classList.toggle("hidden", s.dataset.section !== name));
    document.querySelectorAll("[data-view]").forEach((a) => a.classList.toggle("active", a.dataset.view === name));
    if (name === "mcp") mcpState.before = 0;
    if (name === "messages") msgState.before = 0;
  }
  refresh();
  clearInterval(timer);
  timer = setInterval(refresh, REFRESH_MS);
}

async function refresh() {
  if (document.hidden) return;
  try {
    await views[current]();
    banner("");
  } catch (x) {
    if (x.message !== "signed out") banner("Could not load: " + x.message);
  }
}

window.addEventListener("hashchange", route);
document.addEventListener("visibilitychange", () => { if (!document.hidden && current) refresh(); });

// ---- overview ---------------------------------------------------------------

function tile(label, value, sub, tone) {
  return el("div", { class: "tile " + (tone || "") },
    el("div", { class: "value", text: String(value) }),
    el("div", { class: "label", text: label }),
    sub ? el("div", { class: "sub", text: sub }) : null);
}

async function overview() {
  const d = await api("overview");
  const o = d.overview;
  $("version").textContent = d.version;
  $("ov-meta").textContent = `${d.public_url} · up ${duration(d.now - d.started_at)}`;
  const out = o.outbound_24h || {};
  const outTotal = Object.values(out).reduce((a, b) => a + b, 0);
  const problems = (out.failed || 0) + (out.unknown || 0);
  $("ov-tiles").replaceChildren(
    tile("Phones online", `${d.connected} / ${o.devices.active}`,
      o.devices.pending ? `${o.devices.pending} awaiting verification` : "active phones connected",
      o.devices.active === 0 ? "bad" : d.connected < o.devices.active ? "warn" : "ok"),
    tile("Sent (24h)", outTotal, problems ? `${problems} failed or unknown` : "no failures", problems ? "warn" : ""),
    tile("Received (24h)", o.inbound_24h),
    tile("Waiting for a phone", o.backlog, `${o.in_flight} on the phone now`, o.backlog > 0 && d.connected === 0 ? "warn" : ""),
    tile("MCP requests (24h)", o.mcp_24h.requests, `${o.mcp_24h.tool_calls} tool calls, ${o.mcp_24h.errors} errors`,
      o.mcp_24h.errors ? "warn" : ""),
    tile("API keys", o.api_keys.active, o.api_keys.revoked ? `${o.api_keys.revoked} revoked` : "active"),
    tile("Webhooks", o.webhooks.endpoints, `${o.webhooks.pending} pending, ${o.webhooks.dead_24h} dead (24h)`,
      o.webhooks.dead_24h ? "bad" : ""),
  );
  const order = ["queued", "dispatched", "accepted", "sending", "sent", "delivered", "failed", "unknown"];
  const chips = order.filter((s) => out[s]).map((s) => el("span", { class: "chip" }, badge(s), " ", String(out[s])));
  $("ov-status").replaceChildren(...(chips.length ? chips : [el("span", { class: "muted", text: "Nothing sent yet." })]));
}

// ---- devices ----------------------------------------------------------------

async function devices() {
  const { devices } = await api("devices");
  $("dev-empty").classList.toggle("hidden", devices.length > 0);
  fill($("dev-table").tBodies[0], devices.map((d) => {
    const conn = d.connected
      ? el("div", {}, badge("online", "ok"), el("div", { class: "detail", text: `since ${ago(d.connected_at)} · ${d.remote_addr}` }))
      : badge("offline", d.status === "active" ? "bad" : "");
    const disable = d.status === "disabled" ? null : el("button", {
      class: "danger", text: "Disable",
      onclick: async () => {
        if (!confirm(`Disable ${d.name} (${d.phone_number})?\n\nIt is disconnected and can't reconnect; pair it again to use it. ` +
          "Messages still waiting on the server fail, and ones pushed but not confirmed become unknown.")) return;
        try {
          const r = await api(`devices/${encodeURIComponent(d.id)}/disable`, { method: "POST", body: {} });
          if (r.failed || r.unknown) alert(`Disabled. ${r.failed} queued message(s) failed, ${r.unknown} marked unknown.`);
        } catch (x) { alert(x.message); }
        refresh();
      },
    });
    return el("tr", {},
      el("td", {}, el("div", { text: d.name }), el("div", { class: "detail", text: d.id })),
      el("td", { class: "nowrap", text: d.phone_number }),
      el("td", {}, badge(d.status)),
      el("td", {}, conn),
      el("td", { text: d.battery != null ? d.battery + "%" : "–" }),
      el("td", { text: d.signal != null ? d.signal + " / 4" : "–" }),
      el("td", { text: d.app_version || "–" }),
      el("td", { class: "nowrap", text: ago(d.last_seen_at), title: when(d.last_seen_at) }),
      el("td", {}, disable));
  }));
}

// ---- pairing ----------------------------------------------------------------

$("pair-new").addEventListener("click", async () => {
  try {
    const p = await api("pairing", { method: "POST", body: {} });
    $("pair-qr").src = p.qr_png;
    $("pair-link").value = p.link;
    $("pair-url").textContent = p.public_url;
    pairExpiry = p.expires_at;
    $("pair-result").classList.remove("hidden");
    $("pair-new").textContent = "Create another code";
    pairingExpiryText();
  } catch (x) { banner(x.message); }
});
$("pair-copy").addEventListener("click", (e) => copy($("pair-link").value, e.target));

function pairingExpiryText() {
  const left = pairExpiry - Date.now();
  $("pair-expiry").textContent = left > 0
    ? `Works once. Expires in ${Math.ceil(left / 60000)} min.`
    : "This code has expired. Create a new one.";
  $("pair-qr").classList.toggle("hidden", left <= 0);
}

async function pairing() {
  if (pairExpiry) pairingExpiryText();
  const { devices } = await api("devices");
  const pending = devices.filter((d) => d.status === "pending_verification");
  $("pair-pending").replaceChildren(...(pending.length ? pending.map((d) =>
    el("div", { class: "card" },
      el("b", { text: d.name }), " · ", d.phone_number, " · ",
      d.connected ? badge("connected, waiting for the verification SMS", "warn") : badge("not connected", "bad"),
      el("div", { class: "detail muted small", text: `paired ${ago(d.created_at)}` }))) : ["None."]));
}

// ---- API keys ---------------------------------------------------------------

$("key-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  try {
    const r = await api("keys", { method: "POST", body: { name: $("key-name").value } });
    $("key-name").value = "";
    $("key-secret-value").textContent = r.secret;
    $("key-secret-cmd").textContent = `claude mcp add --transport http smsmcp ${r.mcp_url} --header "Authorization: Bearer ${r.secret}"`;
    $("key-secret").classList.remove("hidden");
    refresh();
  } catch (x) { alert(x.message); }
});
$("key-secret-copy").addEventListener("click", (e) => copy($("key-secret-value").textContent, e.target));
$("key-secret-close").addEventListener("click", () => {
  $("key-secret-value").textContent = "";
  $("key-secret-cmd").textContent = "";
  $("key-secret").classList.add("hidden");
});

async function keys() {
  const { keys } = await api("keys");
  fill($("key-table").tBodies[0], keys.slice().reverse().map((k) => el("tr", {},
    el("td", { text: k.name }),
    el("td", { class: "nowrap muted", text: k.id }),
    el("td", {}, el("code", { text: k.prefix + "…" })),
    el("td", { class: "nowrap", text: when(k.created_at) }),
    el("td", { class: "nowrap", text: ago(k.last_used_at), title: when(k.last_used_at) }),
    el("td", {}, k.revoked_at ? badge("revoked", "bad") : badge("active", "ok")),
    el("td", {}, k.revoked_at ? null : el("button", {
      class: "danger", text: "Revoke",
      onclick: async () => {
        if (!confirm(`Revoke "${k.name}"? Agents using it stop working immediately.`)) return;
        try { await api(`keys/${encodeURIComponent(k.id)}/revoke`, { method: "POST", body: {} }); } catch (x) { alert(x.message); }
        refresh();
      },
    })))));
  const sel = $("mcp-key");
  const chosen = sel.value;
  sel.replaceChildren(el("option", { value: "", text: "All keys" }),
    el("option", { value: "local", text: "local (stdio)" }),
    ...keys.map((k) => el("option", { value: k.id, text: k.name })));
  sel.value = chosen;
}

// ---- MCP requests -----------------------------------------------------------

const mcpState = { before: 0, rows: [], open: new Set() };

function mcpQuery(before) {
  const q = new URLSearchParams({ limit: "100" });
  if ($("mcp-key").value) q.set("key", $("mcp-key").value);
  if ($("mcp-tool").value) q.set("tool", $("mcp-tool").value);
  if ($("mcp-errors").checked) q.set("errors", "1");
  if (before) q.set("before", before);
  return "mcp-requests?" + q;
}

async function mcp() {
  if ($("mcp-key").options.length <= 1) await keys().catch(() => {});
  // Auto-refresh only the newest page; older pages stay as loaded.
  if (mcpState.before) return;
  const { requests } = await api(mcpQuery(0));
  mcpState.rows = requests;
  renderMcp();
}

function renderMcp() {
  const rows = mcpState.rows;
  $("mcp-empty").classList.toggle("hidden", rows.length > 0);
  $("mcp-more").classList.toggle("hidden", rows.length === 0 || rows.length % 100 !== 0);
  fill($("mcp-table").tBodies[0], rows.flatMap((r) => {
    const open = mcpState.open.has(r.id);
    const tr = el("tr", {
      class: "clickable" + (open ? " expanded" : ""),
      onclick: () => { open ? mcpState.open.delete(r.id) : mcpState.open.add(r.id); renderMcp(); },
    },
      el("td", { class: "nowrap", text: when(r.created_at) }),
      el("td", { text: r.api_key_name || r.api_key_id }),
      el("td", { class: "nowrap", text: r.method }),
      el("td", { text: r.tool || "" }),
      el("td", { class: "nowrap", text: r.duration_ms + " ms" }),
      el("td", {}, r.error ? badge("error", "bad") : badge("ok", "ok")));
    if (!open) return [tr];
    return [tr, el("tr", { class: "expanded" }, el("td", { colspan: "6" },
      r.params ? el("div", {}, el("div", { class: "muted small", text: "Arguments" }), el("pre", { text: pretty(r.params) })) : null,
      r.error ? el("div", {}, el("div", { class: "muted small", text: "Error" }), el("pre", { text: r.error })) : null,
      !r.params && !r.error ? el("span", { class: "muted", text: "No arguments." }) : null))];
  }));
}

function pretty(s) {
  try { return JSON.stringify(JSON.parse(s), null, 2); } catch { return s; }
}

$("mcp-filter").addEventListener("change", () => { mcpState.before = 0; refresh(); });
$("mcp-more").addEventListener("click", async () => {
  const last = mcpState.rows[mcpState.rows.length - 1];
  mcpState.before = last.id;
  try {
    const { requests } = await api(mcpQuery(last.id));
    mcpState.rows = mcpState.rows.concat(requests);
    renderMcp();
    if (requests.length < 100) $("mcp-more").classList.add("hidden");
  } catch (x) { banner(x.message); }
});

// ---- messages ---------------------------------------------------------------

const msgState = { before: 0, rows: [] };
let sendKey = newKey();

function msgQuery(before) {
  const q = new URLSearchParams({ limit: "100" });
  for (const [id, k] of [["msg-number", "number"], ["msg-direction", "direction"], ["msg-status", "status"]]) {
    if ($(id).value.trim()) q.set(k, $(id).value.trim());
  }
  if (before) q.set("before", before);
  return "messages?" + q;
}

async function messages() {
  const devs = await api("devices");
  const sel = $("send-device");
  const chosen = sel.value;
  sel.replaceChildren(el("option", { value: "", text: "Most recently seen" }),
    ...devs.devices.filter((d) => d.status === "active").map((d) =>
      el("option", { value: d.id, text: `${d.name} (${d.phone_number})${d.connected ? "" : " – offline"}` })));
  sel.value = chosen;
  if (msgState.before) return;
  const { messages } = await api(msgQuery(0));
  msgState.rows = messages;
  renderMessages();
}

function renderMessages() {
  const rows = msgState.rows;
  $("msg-empty").classList.toggle("hidden", rows.length > 0);
  $("msg-more").classList.toggle("hidden", rows.length === 0 || rows.length % 100 !== 0);
  fill($("msg-table").tBodies[0], rows.map((m) => el("tr", {},
    el("td", { class: "nowrap", text: when(m.created_at) }),
    el("td", { text: m.direction === "out" ? "→" : "←", title: m.direction === "out" ? "outbound" : "inbound" }),
    el("td", { class: "nowrap", text: m.peer_number }),
    el("td", { class: "body" }, m.body, m.error ? el("div", { class: "detail error", text: m.error }) : null),
    el("td", {}, badge(m.status)),
    el("td", { text: m.direction === "out" ? String(m.attempts) : "" }))));
}

let filterTimer = null;
$("msg-filter").addEventListener("input", () => {
  clearTimeout(filterTimer);
  filterTimer = setTimeout(() => { msgState.before = 0; refresh(); }, 300);
});
$("msg-filter").addEventListener("submit", (e) => e.preventDefault());
$("msg-more").addEventListener("click", async () => {
  const last = msgState.rows[msgState.rows.length - 1];
  msgState.before = last.created_at;
  try {
    const { messages } = await api(msgQuery(last.created_at));
    msgState.rows = msgState.rows.concat(messages);
    renderMessages();
    if (messages.length < 100) $("msg-more").classList.add("hidden");
  } catch (x) { banner(x.message); }
});

$("send-body").addEventListener("input", () => {
  $("send-count").textContent = `${[...$("send-body").value].length} / 1600`;
  sendKey = newKey(); // a changed message is a new send
});
$("send-to").addEventListener("input", () => { sendKey = newKey(); });

$("send-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const btn = e.submitter;
  const out = $("send-result");
  btn.disabled = true;
  try {
    const r = await api("messages", {
      method: "POST",
      body: { to: $("send-to").value, body: $("send-body").value, device_id: $("send-device").value, idempotency_key: sendKey },
    });
    out.className = "";
    out.textContent = r.duplicate
      ? `Already sent as ${r.message.id} (status ${r.message.status}); not sent again.`
      : `Queued as ${r.message.id}. Watch its status below.`;
    if (!r.duplicate) {
      $("send-body").value = "";
      $("send-count").textContent = "0 / 1600";
      sendKey = newKey();
    }
    msgState.before = 0;
    refresh();
  } catch (x) {
    out.className = "error";
    out.textContent = x.message;
  } finally {
    btn.disabled = false;
  }
});

// ---- webhooks ---------------------------------------------------------------

$("wh-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  try {
    const r = await api("webhooks", { method: "POST", body: { url: $("wh-url").value } });
    $("wh-url").value = "";
    $("wh-secret-value").textContent = r.secret;
    $("wh-secret").classList.remove("hidden");
    refresh();
  } catch (x) { alert(x.message); }
});
$("wh-secret-close").addEventListener("click", () => {
  $("wh-secret-value").textContent = "";
  $("wh-secret").classList.add("hidden");
});

async function webhooks() {
  const { webhooks } = await api("webhooks");
  $("wh-empty").classList.toggle("hidden", webhooks.length > 0);
  fill($("wh-table").tBodies[0], webhooks.map((w) => el("tr", {},
    el("td", { class: "body" }, w.url, el("div", { class: "detail", text: w.id })),
    el("td", { text: String(w.delivered) }),
    el("td", { text: String(w.pending) }),
    el("td", {}, w.dead ? badge(String(w.dead), "bad") : "0"),
    el("td", { class: "body muted small", text: w.last_error || "" }),
    el("td", {}, el("button", {
      class: "danger", text: "Remove",
      onclick: async () => {
        if (!confirm(`Stop sending events to ${w.url}? Pending deliveries are dropped.`)) return;
        try { await api(`webhooks/${encodeURIComponent(w.id)}/remove`, { method: "POST", body: {} }); } catch (x) { alert(x.message); }
        refresh();
      },
    })))));
}

// ---- start ------------------------------------------------------------------

api("session").then((s) => {
  $("version").textContent = s.version || "";
  if (s.authenticated) showApp();
  else {
    showLogin();
    if (!s.token_configured) {
      $("login-error").textContent = "No dashboard token exists yet. Run `smsmcp dashboard` on the server to create one.";
      $("login-error").classList.remove("hidden");
    }
  }
}).catch((x) => { showLogin(); $("login-error").textContent = x.message; $("login-error").classList.remove("hidden"); });
