/* HLS Hydra — dashboard app.js */
"use strict";

const API = "/api/v1";

// ── Tab navigation ───────────────────────────────────────────────────────

document.querySelectorAll(".tab-btn").forEach(btn => {
  btn.addEventListener("click", () => {
    const target = btn.dataset.tab;
    document.querySelectorAll(".tab-btn").forEach(b => b.classList.remove("active"));
    document.querySelectorAll(".tab-panel").forEach(p => p.classList.remove("active"));
    btn.classList.add("active");
    document.getElementById(`tab-${target}`).classList.add("active");
    if (target === "proxies") loadProxies();
    if (target === "settings") loadSettings();
  });
});

// ── WebSocket ────────────────────────────────────────────────────────────

let ws = null;
let wsReconnectTimer = null;

function wsConnect() {
  const proto = location.protocol === "https:" ? "wss" : "ws";
  ws = new WebSocket(`${proto}://${location.host}/ws/events`);

  ws.addEventListener("open", () => {
    setWsStatus(true);
    appendLog("WebSocket connected.", "success");
    clearTimeout(wsReconnectTimer);
    wsReconnectTimer = null;
  });

  ws.addEventListener("close", () => {
    setWsStatus(false);
    appendLog("WebSocket disconnected. Reconnecting…", "error");
    wsReconnectTimer = setTimeout(wsConnect, 4000);
  });

  ws.addEventListener("error", () => appendLog("WebSocket error.", "error"));

  ws.addEventListener("message", evt => {
    let data;
    try { data = JSON.parse(evt.data); } catch { return; }
    handleWsEvent(data);
  });
}

function handleWsEvent({ type, job_id, status, segments_done, total_segments, message, error }) {
  if (type === "job_status") {
    const seg = segments_done != null ? ` (${segments_done}/${total_segments ?? "?"} segs)` : "";
    appendLog(`[${shortId(job_id)}] status → ${status}${seg}`, "event");
    updateJobRow(job_id, { status, segments_done, total_segments });
  } else if (type === "segment_done") {
    updateJobRow(job_id, { segments_done, total_segments });
  } else if (type === "error") {
    appendLog(`[${shortId(job_id)}] ERROR: ${error || message}`, "error");
    updateJobRow(job_id, { status: "failed" });
  } else if (message) {
    appendLog(message, "event");
  }
}

function setWsStatus(connected) {
  document.getElementById("ws-dot").classList.toggle("connected", connected);
  document.getElementById("ws-label").textContent = connected ? "Connected" : "Disconnected";
}

// ── Jobs ─────────────────────────────────────────────────────────────────

async function handleSubmit(event) {
  event.preventDefault();
  const url = document.getElementById("url-input").value.trim();
  if (url) await submitJob(url);
}

async function submitJob(url) {
  const btn = document.getElementById("submit-btn");
  const errEl = document.getElementById("form-error");
  btn.disabled = true;
  errEl.textContent = "";

  try {
    const createRes = await apiFetch("/jobs", {
      method: "POST",
      body: JSON.stringify({ url }),
    });
    appendLog(`Created job ${shortId(createRes.id)} for ${url}`, "success");

    await apiFetch(`/jobs/${createRes.id}/start`, { method: "POST" });
    appendLog(`Started job ${shortId(createRes.id)}`, "success");
    document.getElementById("url-input").value = "";
    await loadJobs();
  } catch (err) {
    errEl.textContent = err.message;
    appendLog(`Submit error: ${err.message}`, "error");
  } finally {
    btn.disabled = false;
  }
}

async function loadJobs() {
  try {
    const jobs = await apiFetch("/jobs");
    renderJobsTable(jobs);
  } catch (err) {
    appendLog(`Failed to load jobs: ${err.message}`, "error");
  }
}

async function pauseJob(id) {
  try {
    await apiFetch(`/jobs/${id}/pause`, { method: "POST" });
    appendLog(`Paused job ${shortId(id)}`, "event");
    await loadJobs();
  } catch (err) {
    appendLog(`Pause error: ${err.message}`, "error");
  }
}

async function cancelJob(id) {
  if (!confirm(`Cancel job ${shortId(id)}?`)) return;
  try {
    await apiFetch(`/jobs/${id}`, { method: "DELETE" });
    appendLog(`Cancelled job ${shortId(id)}`, "event");
    await loadJobs();
  } catch (err) {
    appendLog(`Cancel error: ${err.message}`, "error");
  }
}

function renderJobsTable(jobs) {
  const tbody = document.getElementById("jobs-tbody");
  if (!jobs || !jobs.length) {
    tbody.innerHTML = `<tr id="empty-row"><td colspan="5" class="empty-cell">No jobs yet. Submit a URL above to get started.</td></tr>`;
    return;
  }
  jobs.sort((a, b) => new Date(b.created_at) - new Date(a.created_at));
  tbody.innerHTML = jobs.map(buildJobRow).join("");
}

function buildJobRow(job) {
  const isPaused  = job.status === "paused";
  const isRunning = job.status === "running" || job.status === "pending";
  const isDone    = ["done","failed","cancelled"].includes(job.status);

  const segInfo = job.segments_done != null
    ? ` <span style="font-size:.78rem;color:var(--text-muted)">(${job.segments_done}/${job.total_segments ?? "?"})</span>`
    : "";
  const pauseBtn = (isRunning || isPaused)
    ? `<button class="btn-sm" onclick="pauseJob('${job.id}')">${isPaused ? "Resume" : "Pause"}</button> `
    : "";
  const cancelBtn = !isDone
    ? `<button class="btn-sm danger" onclick="cancelJob('${job.id}')">Cancel</button>`
    : "";

  return `
  <tr id="row-${job.id}">
    <td class="col-id" title="${job.id}">${shortId(job.id)}</td>
    <td class="col-url" title="${escHtml(job.url)}">${escHtml(truncate(job.url, 60))}</td>
    <td class="col-status">${statusBadge(job.status)}${segInfo}</td>
    <td class="col-created">${formatDate(job.created_at)}</td>
    <td class="col-actions">${pauseBtn}${cancelBtn}</td>
  </tr>`.trim();
}

function updateJobRow(jobId, patch) {
  const row = document.getElementById(`row-${jobId}`);
  if (!row) { loadJobs(); return; }

  if (patch.status !== undefined) {
    const sc = row.querySelector(".col-status");
    if (sc) {
      const seg = sc.querySelector("span");
      sc.innerHTML = statusBadge(patch.status) + (seg ? seg.outerHTML : "");
    }
    const ac = row.querySelector(".col-actions");
    if (ac) {
      const isPaused  = patch.status === "paused";
      const isRunning = patch.status === "running" || patch.status === "pending";
      const isDone    = ["done","failed","cancelled"].includes(patch.status);
      ac.innerHTML =
        (isRunning || isPaused ? `<button class="btn-sm" onclick="pauseJob('${jobId}')">${isPaused ? "Resume" : "Pause"}</button> ` : "") +
        (!isDone ? `<button class="btn-sm danger" onclick="cancelJob('${jobId}')">Cancel</button>` : "");
    }
  }

  if (patch.segments_done != null) {
    const sc = row.querySelector(".col-status");
    if (sc) {
      const total = patch.total_segments ?? "?";
      const html = ` <span style="font-size:.78rem;color:var(--text-muted)" data-total="${total}">(${patch.segments_done}/${total})</span>`;
      const seg = sc.querySelector("span");
      if (seg) seg.outerHTML = html; else sc.insertAdjacentHTML("beforeend", html);
    }
  }
}

function statusBadge(status) {
  return `<span class="badge badge-${status}">${status}</span>`;
}

// ── Proxies ──────────────────────────────────────────────────────────────

async function loadProxies() {
  try {
    const proxies = await apiFetch("/proxies");
    renderProxiesTable(proxies);
  } catch (err) {
    appendLog(`Failed to load proxies: ${err.message}`, "error");
  }
}

function renderProxiesTable(proxies) {
  const tbody = document.getElementById("proxies-tbody");
  if (!proxies || !proxies.length) {
    tbody.innerHTML = `<tr><td colspan="6" class="empty-cell">No active proxies.</td></tr>`;
    return;
  }
  proxies.sort((a, b) => b.health - a.health);
  tbody.innerHTML = proxies.map(buildProxyRow).join("");
}

function buildProxyRow(p) {
  const pct = Math.round(p.health * 100);
  const hColor = p.health > 0.6 ? "#34d399" : p.health > 0.3 ? "#fbbf24" : "#f87171";
  const source = p.cloud_provider
    ? `<span class="source-badge source-cloud">${p.cloud_provider}</span>`
    : `<span class="source-badge source-free">free</span>`;

  return `
  <tr>
    <td><code>${escHtml(p.ip)}:${p.port}</code></td>
    <td>${escHtml(p.proxy_type)}</td>
    <td class="col-health">
      <div class="health-bar">
        <div class="health-track"><div class="health-fill" style="width:${pct}%;background:${hColor}"></div></div>
        <span class="health-label">${pct}%</span>
      </div>
    </td>
    <td>${source}${p.region ? ` <span style="font-size:.78rem;color:var(--text-muted)">${escHtml(p.region)}</span>` : ""}</td>
    <td style="font-size:.85rem;color:var(--text-muted)">${p.successes} / ${p.failures}</td>
    <td><button class="btn-sm danger" onclick="deactivateProxy('${p.id}')">Remove</button></td>
  </tr>`.trim();
}

async function handleAddProxy(event) {
  event.preventDefault();
  const errEl = document.getElementById("add-proxy-error");
  errEl.textContent = "";
  const ip   = document.getElementById("proxy-ip").value.trim();
  const port = parseInt(document.getElementById("proxy-port").value, 10);
  const type = document.getElementById("proxy-type").value;

  try {
    await apiFetch("/proxies", {
      method: "POST",
      body: JSON.stringify({ ip, port, proxy_type: type }),
    });
    appendLog(`Added proxy ${ip}:${port}`, "success");
    event.target.reset();
    await loadProxies();
  } catch (err) {
    errEl.textContent = err.message;
  }
}

async function handleSpawn(event) {
  event.preventDefault();
  const errEl = document.getElementById("spawn-error");
  errEl.textContent = "";
  const provider = document.getElementById("spawn-provider").value;
  const count    = parseInt(document.getElementById("spawn-count").value, 10);
  const region   = document.getElementById("spawn-region").value.trim();

  try {
    const proxies = await apiFetch("/proxies/spawn", {
      method: "POST",
      body: JSON.stringify({ provider, count, region }),
    });
    appendLog(`Spawned ${proxies.length} proxy/proxies via ${provider}`, "success");
    await loadProxies();
  } catch (err) {
    errEl.textContent = err.message;
  }
}

async function deactivateProxy(id) {
  if (!confirm("Remove this proxy from the pool?")) return;
  try {
    await apiFetch(`/proxies/${id}`, { method: "DELETE" });
    appendLog(`Removed proxy ${shortId(id)}`, "event");
    await loadProxies();
  } catch (err) {
    appendLog(`Remove error: ${err.message}`, "error");
  }
}

async function handleBulkAdd() {
  const msg = document.getElementById("bulk-msg");
  const text = document.getElementById("bulk-textarea").value.trim();
  msg.className = "field-msg";
  msg.textContent = "";

  if (!text) {
    msg.className = "field-msg error";
    msg.textContent = "Paste at least one ip:port entry.";
    return;
  }

  try {
    const res = await fetch(`${API}/proxies/bulk`, {
      method: "POST",
      headers: { "Content-Type": "text/plain" },
      body: text,
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.detail || `HTTP ${res.status}`);
    msg.textContent = `Added ${data.added}, skipped ${data.skipped}.`;
    appendLog(`Bulk add: +${data.added} proxies (${data.skipped} skipped)`, "success");
    if (data.added > 0) {
      document.getElementById("bulk-textarea").value = "";
      await loadProxies();
    }
  } catch (err) {
    msg.className = "field-msg error";
    msg.textContent = err.message;
  }
}

async function loadFreeProxies() {
  const btn = document.getElementById("load-free-btn");
  const msg = document.getElementById("free-proxy-msg");
  btn.disabled = true;
  msg.className = "field-msg";
  msg.textContent = "Loading…";
  try {
    const res = await apiFetch("/proxies/load-free", { method: "POST" });
    msg.textContent = `Done — ${res.added} proxy/proxies added.`;
    appendLog(`Free proxy refresh: +${res.added} added`, "success");
    await loadProxies();
  } catch (err) {
    msg.className = "field-msg error";
    msg.textContent = err.message;
  } finally {
    btn.disabled = false;
  }
}

// ── Settings ─────────────────────────────────────────────────────────────

async function loadSettings() {
  try {
    const s = await apiFetch("/settings");
    applySettingsToForm(s);
  } catch (err) {
    appendLog(`Failed to load settings: ${err.message}`, "error");
  }
}

function applySettingsToForm(s) {
  setVal("set-source-pref",    s.proxy_source_preference);
  setVal("set-strategy",       s.proxy_spawn_strategy);
  setVal("set-providers",      (s.proxy_auto_spawn_providers || []).join(","));
  setVal("set-region",         s.proxy_auto_spawn_region ?? "");
  setVal("set-count",          s.proxy_auto_spawn_count ?? "");
  setVal("set-min-healthy",    s.proxy_auto_spawn_min_healthy ?? "");
  setVal("set-soft",           s.proxy_budget_soft_limit ?? "");
  setVal("set-hard",           s.proxy_budget_hard_limit ?? "");
  setVal("set-free-sources",   (s.proxy_free_list_sources || []).join("\n"));
  setVal("set-watch-interval", s.proxy_free_list_watch_interval ?? "");
  setChecked("set-check-before-add", s.proxy_free_list_check_before_add);
  setVal("set-hc-interval",   s.proxy_health_check_interval ?? "");
  setVal("set-max-fail",       s.proxy_max_failures ?? "");
}

async function handleSaveSettings(event) {
  event.preventDefault();
  const btn = document.getElementById("save-settings-btn");
  const msg = document.getElementById("settings-msg");
  btn.disabled = true;
  msg.className = "field-msg";
  msg.textContent = "";

  const providers = document.getElementById("set-providers").value
    .split(",").map(s => s.trim()).filter(Boolean);

  const freeSources = document.getElementById("set-free-sources").value
    .split("\n").map(s => s.trim()).filter(Boolean);

  const payload = {
    proxy_source_preference:           getVal("set-source-pref"),
    proxy_spawn_strategy:              getVal("set-strategy"),
    proxy_auto_spawn_providers:        providers,
    proxy_auto_spawn_region:           getVal("set-region") || undefined,
    proxy_auto_spawn_count:            intOrUndef("set-count"),
    proxy_auto_spawn_min_healthy:      intOrUndef("set-min-healthy"),
    proxy_budget_soft_limit:           intOrUndef("set-soft"),
    proxy_budget_hard_limit:           intOrUndef("set-hard"),
    proxy_free_list_sources:           freeSources,
    proxy_free_list_check_before_add:  getChecked("set-check-before-add"),
    proxy_free_list_watch_interval:    intOrUndef("set-watch-interval"),
    proxy_health_check_interval:       intOrUndef("set-hc-interval"),
    proxy_max_failures:                intOrUndef("set-max-fail"),
  };

  // Strip undefined values
  Object.keys(payload).forEach(k => payload[k] === undefined && delete payload[k]);

  try {
    const updated = await apiFetch("/settings", {
      method: "PATCH",
      body: JSON.stringify(payload),
    });
    applySettingsToForm(updated);
    msg.textContent = "Settings saved.";
    setTimeout(() => { msg.textContent = ""; }, 3000);
  } catch (err) {
    msg.className = "field-msg error";
    msg.textContent = err.message;
  } finally {
    btn.disabled = false;
  }
}

// ── Log panel ─────────────────────────────────────────────────────────────

function appendLog(msg, cls = "log-line") {
  const panel = document.getElementById("log-panel");
  const line = document.createElement("div");
  line.className = `log-line ${cls}`;
  const ts = new Date().toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
  line.textContent = `[${ts}] ${msg}`;
  panel.appendChild(line);
  panel.scrollTop = panel.scrollHeight;
  while (panel.children.length > 300) panel.removeChild(panel.firstChild);
}

function clearLog() {
  document.getElementById("log-panel").innerHTML = "";
}

// ── API helper ────────────────────────────────────────────────────────────

async function apiFetch(path, opts = {}) {
  const res = await fetch(`${API}${path}`, {
    headers: { "Content-Type": "application/json", ...(opts.headers || {}) },
    ...opts,
  });
  if (res.status === 204) return null;
  const body = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(body.detail || `HTTP ${res.status}`);
  return body;
}

// ── DOM helpers ───────────────────────────────────────────────────────────

function setVal(id, val)        { const el = document.getElementById(id); if (el) el.value = val ?? ""; }
function getVal(id)             { return document.getElementById(id)?.value ?? ""; }
function setChecked(id, val)    { const el = document.getElementById(id); if (el) el.checked = !!val; }
function getChecked(id)         { return document.getElementById(id)?.checked ?? false; }
function intOrUndef(id)         { const v = getVal(id); return v !== "" ? parseInt(v, 10) : undefined; }

// ── Utilities ─────────────────────────────────────────────────────────────

function shortId(id) {
  if (!id) return "–";
  return id.length > 12 ? id.slice(0, 8) + "…" : id;
}

function truncate(str, max) {
  if (!str) return "";
  return str.length > max ? str.slice(0, max) + "…" : str;
}

function escHtml(str) {
  return String(str)
    .replace(/&/g,"&amp;").replace(/</g,"&lt;").replace(/>/g,"&gt;").replace(/"/g,"&quot;");
}

function formatDate(iso) {
  if (!iso) return "–";
  const d = new Date(iso);
  return isNaN(d) ? iso : d.toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
}

// ── Init ──────────────────────────────────────────────────────────────────

(function init() {
  wsConnect();
  loadJobs();
  setInterval(loadJobs, 10_000);
})();
