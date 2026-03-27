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
    if (target === "proxies")   loadProxies();
    if (target === "settings")  loadSettings();
    if (target === "downloads") loadDownloads();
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

// ── Job detail state ─────────────────────────────────────────────────────

let openDetailId = null;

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
    closeDetail();
    tbody.innerHTML = `<tr id="empty-row"><td colspan="5" class="empty-cell">No jobs yet. Submit a URL above to get started.</td></tr>`;
    return;
  }
  jobs.sort((a, b) => new Date(b.created_at) - new Date(a.created_at));

  // Preserve open detail across re-renders
  const savedDetailId   = openDetailId;
  const savedDetailEl   = savedDetailId ? document.getElementById(`detail-${savedDetailId}`) : null;
  const savedDetailHtml = savedDetailEl ? savedDetailEl.outerHTML : null;

  tbody.innerHTML = jobs.map(buildJobRow).join("");

  if (savedDetailId && savedDetailHtml) {
    const jobRow = document.getElementById(`row-${savedDetailId}`);
    if (jobRow) {
      jobRow.classList.add("row-expanded");
      jobRow.insertAdjacentHTML("afterend", savedDetailHtml);
    } else {
      openDetailId = null; // job disappeared from list
    }
  }
}

function buildJobRow(job) {
  const isPaused  = job.status === "paused";
  const isRunning = job.status === "running" || job.status === "pending";
  const isDone    = ["done","failed","cancelled"].includes(job.status);

  const pauseBtn = (isRunning || isPaused)
    ? `<button class="btn-sm" onclick="event.stopPropagation();pauseJob('${job.id}')">${isPaused ? "Resume" : "Pause"}</button> `
    : "";
  const cancelBtn = !isDone
    ? `<button class="btn-sm danger" onclick="event.stopPropagation();cancelJob('${job.id}')">Cancel</button>`
    : "";

  const progressHtml = job.segments_done != null
    ? buildMiniProgress(job.segments_done, job.total_segments)
    : "";
  const errorHtml = (job.status === "failed" && job.error_msg)
    ? `<span class="error-inline" title="${escHtml(job.error_msg)}">${escHtml(truncate(job.error_msg, 80))}</span>`
    : "";

  return `
  <tr id="row-${job.id}" class="row-clickable" data-status="${job.status}" onclick="toggleDetail('${job.id}')">
    <td class="col-id" title="${job.id}">${shortId(job.id)}</td>
    <td class="col-url" title="${escHtml(job.url)}">${escHtml(truncate(job.url, 60))}</td>
    <td class="col-status">${statusBadge(job.status)}${progressHtml}${errorHtml}</td>
    <td class="col-created">${formatDate(job.created_at)}</td>
    <td class="col-actions">${pauseBtn}${cancelBtn}</td>
  </tr>`.trim();
}

function buildMiniProgress(done, total) {
  if (total == null || total === "?") {
    return `<div class="progress-mini-wrap"><span class="progress-mini-label">${done}/? segs</span></div>`;
  }
  const pct = total > 0 ? Math.round((done / total) * 100) : 0;
  return `
  <div class="progress-mini-wrap">
    <div class="progress-mini-track"><div class="progress-mini-fill" style="width:${pct}%"></div></div>
    <span class="progress-mini-label">${done}/${total}</span>
  </div>`.trim();
}

function updateJobRow(jobId, patch) {
  const row = document.getElementById(`row-${jobId}`);
  if (!row) { loadJobs(); return; }

  if (patch.status !== undefined) {
    row.dataset.status = patch.status;
    const sc = row.querySelector(".col-status");
    if (sc) {
      const progressEl = sc.querySelector(".progress-mini-wrap");
      const errorEl    = sc.querySelector(".error-inline");
      sc.innerHTML = statusBadge(patch.status)
        + (progressEl ? progressEl.outerHTML : "")
        + (errorEl    ? errorEl.outerHTML    : "");
    }
    const ac = row.querySelector(".col-actions");
    if (ac) {
      const isPaused  = patch.status === "paused";
      const isRunning = patch.status === "running" || patch.status === "pending";
      const isDone    = ["done","failed","cancelled"].includes(patch.status);
      ac.innerHTML =
        (isRunning || isPaused ? `<button class="btn-sm" onclick="event.stopPropagation();pauseJob('${jobId}')">${isPaused ? "Resume" : "Pause"}</button> ` : "") +
        (!isDone ? `<button class="btn-sm danger" onclick="event.stopPropagation();cancelJob('${jobId}')">Cancel</button>` : "");
    }
  }

  if (patch.segments_done != null) {
    const sc = row.querySelector(".col-status");
    if (sc) {
      const html = buildMiniProgress(patch.segments_done, patch.total_segments);
      const existing = sc.querySelector(".progress-mini-wrap");
      if (existing) existing.outerHTML = html; else sc.insertAdjacentHTML("beforeend", html);
    }
  }
}

function statusBadge(status) {
  return `<span class="badge badge-${status}">${status}</span>`;
}

// ── Job detail drawer ─────────────────────────────────────────────────────

async function toggleDetail(jobId) {
  if (openDetailId === jobId) { closeDetail(); return; }
  closeDetail();
  openDetailId = jobId;

  const row = document.getElementById(`row-${jobId}`);
  if (!row) return;
  row.classList.add("row-expanded");

  const detailTr = document.createElement("tr");
  detailTr.id = `detail-${jobId}`;
  detailTr.className = "job-detail-row";
  detailTr.innerHTML = `<td colspan="5"><div class="detail-panel"><span style="color:var(--text-muted)">Loading…</span></div></td>`;
  row.insertAdjacentElement("afterend", detailTr);

  await _fetchAndRenderDetail(jobId);
}

function closeDetail() {
  if (!openDetailId) return;
  const row = document.getElementById(`row-${openDetailId}`);
  if (row) row.classList.remove("row-expanded");
  const detailTr = document.getElementById(`detail-${openDetailId}`);
  if (detailTr) detailTr.remove();
  openDetailId = null;
}

async function loadJobDetail(jobId) {
  const detailTr = document.getElementById(`detail-${jobId}`);
  if (!detailTr) return;
  const panel = detailTr.querySelector(".detail-panel");
  if (panel) panel.innerHTML = `<span style="color:var(--text-muted)">Refreshing…</span>`;
  await _fetchAndRenderDetail(jobId);
}

async function _fetchAndRenderDetail(jobId) {
  const detailTr = document.getElementById(`detail-${jobId}`);
  if (!detailTr) return;
  const panel = detailTr.querySelector(".detail-panel");
  try {
    const [job, segments, logs] = await Promise.all([
      apiFetch(`/jobs/${jobId}`),
      apiFetch(`/jobs/${jobId}/segments`),
      apiFetch(`/jobs/${jobId}/logs?limit=50`),
    ]);
    panel.innerHTML = _renderDetailContent(job, segments, logs, jobId);
  } catch (err) {
    panel.innerHTML = `<span class="error-inline">Failed to load detail: ${escHtml(err.message)}</span>`;
  }
}

function _renderDetailContent(job, segments, logs, jobId) {
  // Metadata
  const metaRows = [
    ["URL",        `<a href="${escHtml(job.url)}" target="_blank" rel="noopener">${escHtml(truncate(job.url, 90))}</a>`],
    ["Stream URL", job.stream_url    ? `<code style="word-break:break-all">${escHtml(truncate(job.stream_url,120))}</code>` : "–"],
    ["Format",     job.stream_format ? escHtml(job.stream_format) : "–"],
    ["Output",     job.output_path   ? `<code>${escHtml(job.output_path)}</code>` : "–"],
    ["Created",    formatDate(job.created_at)],
    ["Started",    formatDate(job.started_at)],
    ["Ended",      formatDate(job.ended_at)],
  ];
  if (job.error_msg) {
    metaRows.push(["Error", `<span class="error-inline">${escHtml(job.error_msg)}</span>`]);
  }
  const metaHtml = metaRows.map(([k, v]) =>
    `<div class="detail-meta-row"><span class="detail-meta-key">${escHtml(k)}</span><span class="detail-meta-val">${v}</span></div>`
  ).join("");

  // Segment counts + grid
  const counts = {};
  for (const s of segments) counts[s.state] = (counts[s.state] || 0) + 1;
  const countStr = Object.entries(counts).map(([st, n]) => `${n} ${st}`).join(" · ") || "none";
  const segGridHtml = segments.length > 0
    ? `<div class="seg-grid">${segments.map(s =>
        `<span class="seg-dot seg-${s.state}" title="#${s.index} — ${s.state}${s.proxy_used ? " via " + s.proxy_used : ""}${s.bytes_downloaded ? " (" + fmtBytes(s.bytes_downloaded) + ")" : ""}"></span>`
      ).join("")}</div>`
    : `<span class="detail-empty">No segments yet.</span>`;

  // Proxy stats
  const proxyStatsHtml = _buildProxyStats(segments);

  // Logs
  const logsHtml = logs.length > 0
    ? logs.map(l => {
        const lvl = (l.level || "").toLowerCase();
        const ts  = l.ts ? new Date(l.ts).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" }) : "";
        return `<div class="detail-log-line detail-log-${lvl}"><span class="detail-log-ts">${ts}</span><span class="detail-log-level">${escHtml(l.level)}</span><span>${escHtml(l.msg)}</span></div>`;
      }).join("")
    : `<span class="detail-empty">No logs.</span>`;

  const downloadBtn = (job.status === "done" && job.output_path)
    ? `<a class="btn-sm" href="${API}/jobs/${jobId}/download">Download</a>`
    : "";

  return `
    <div class="detail-header">
      <span>Job <code>${shortId(jobId)}</code></span>
      <div class="detail-header-actions">
        ${downloadBtn}
        <button class="btn-sm" onclick="loadJobDetail('${jobId}')">Refresh</button>
        <button class="btn-sm" onclick="closeDetail()">✕ Close</button>
      </div>
    </div>
    <div class="detail-body">
      <div class="detail-left">
        <div class="detail-section-title">Metadata</div>
        <div class="detail-meta">${metaHtml}</div>
      </div>
      <div class="detail-right">
        <div class="detail-section-title">Segments <span class="hint">${countStr}</span></div>
        ${segGridHtml}
        <div class="proxy-stats-wrap">
          <div class="detail-section-title" style="margin-top:.75rem">Proxy Usage</div>
          ${proxyStatsHtml}
        </div>
      </div>
    </div>
    <div class="detail-logs-section">
      <div class="detail-section-title">Recent Logs <span class="hint">(${logs.length})</span></div>
      <div class="detail-logs">${logsHtml}</div>
    </div>
  `.trim();
}

function _buildProxyStats(segments) {
  const stats = {};
  let directDone = 0, directFailed = 0;

  for (const s of segments) {
    if (!s.proxy_used) {
      if (s.state === "done")   directDone++;
      if (s.state === "failed") directFailed++;
      continue;
    }
    if (!stats[s.proxy_used]) stats[s.proxy_used] = { done: 0, failed: 0 };
    if (s.state === "done")   stats[s.proxy_used].done++;
    if (s.state === "failed") stats[s.proxy_used].failed++;
  }

  const entries = Object.entries(stats);
  if (directDone + directFailed > 0) {
    entries.unshift(["direct", { done: directDone, failed: directFailed }]);
  }

  if (!entries.length) return `<span class="detail-empty">No proxy data yet.</span>`;

  const rows = entries.map(([proxy, c]) => {
    const total = c.done + c.failed;
    const pct   = total > 0 ? Math.round((c.done / total) * 100) : 0;
    const barColor = pct >= 80 ? "var(--color-done)" : pct >= 40 ? "var(--color-paused)" : "var(--color-failed)";
    return `<tr>
      <td><code style="font-size:.72rem">${escHtml(proxy)}</code></td>
      <td class="proxy-stat-done">${c.done}</td>
      <td class="proxy-stat-failed">${c.failed}</td>
      <td>
        <div class="proxy-bar-wrap">
          <div class="proxy-bar-track"><div class="proxy-bar-fill" style="width:${pct}%;background:${barColor}"></div></div>
          <span style="font-size:.72rem;color:var(--text-muted);white-space:nowrap">${pct}%</span>
        </div>
      </td>
    </tr>`;
  }).join("");

  return `<table class="proxy-stats-table">
    <thead><tr><th>Proxy</th><th>Done</th><th>Failed</th><th>Rate</th></tr></thead>
    <tbody>${rows}</tbody>
  </table>`;
}

function fmtBytes(n) {
  if (n < 1024) return `${n} B`;
  if (n < 1048576) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1048576).toFixed(1)} MB`;
}

// ── Downloads ────────────────────────────────────────────────────────────

async function loadDownloads() {
  try {
    const jobs = await apiFetch("/jobs?status_filter=done&limit=100");
    renderDownloadsGrid(jobs || []);
  } catch (err) {
    appendLog(`Failed to load downloads: ${err.message}`, "error");
  }
}

function renderDownloadsGrid(jobs) {
  const grid = document.getElementById("downloads-grid");
  const done = (jobs || []).filter(j => j.output_path);
  if (!done.length) {
    grid.innerHTML = `<p class="detail-empty">No completed downloads yet.</p>`;
    return;
  }
  done.sort((a, b) => new Date(b.ended_at || b.created_at) - new Date(a.ended_at || a.created_at));
  grid.innerHTML = done.map(buildVideoCard).join("");
}

function buildVideoCard(job) {
  const filename = job.output_path ? job.output_path.split("/").pop() : "output";
  return `
<div class="video-card" id="vcard-${job.id}">
  <div class="preview-wrap" id="preview-${job.id}" onclick="loadPreview('${job.id}')">
    <div class="preview-placeholder">▶</div>
  </div>
  <div class="video-card-body">
    <div class="video-card-url" title="${escHtml(job.url)}">${escHtml(job.url)}</div>
    <div class="video-card-meta">${escHtml(filename)} · ${formatDate(job.ended_at)}</div>
    <div class="video-card-actions">
      <a class="btn-sm" href="${API}/jobs/${job.id}/download" download="${escHtml(filename)}">Download</a>
      <button class="btn-sm" onclick="loadPreview('${job.id}')">Preview</button>
    </div>
  </div>
</div>`.trim();
}

function loadPreview(jobId) {
  const wrap = document.getElementById(`preview-${jobId}`);
  if (!wrap || wrap.querySelector("img")) return;
  wrap.innerHTML = `<div class="preview-placeholder preview-loading">⟳</div>`;
  const img = new Image();
  img.onload = () => { wrap.innerHTML = ""; wrap.appendChild(img); };
  img.onerror = () => {
    wrap.innerHTML = `<div class="preview-placeholder" style="font-size:.8rem;color:var(--color-failed)">Preview unavailable</div>`;
  };
  img.src = `${API}/jobs/${jobId}/preview`;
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

// ── Theme ─────────────────────────────────────────────────────────────────

function applyTheme(theme) {
  document.documentElement.dataset.theme = theme;
  const icon = document.getElementById("theme-icon");
  if (icon) icon.textContent = theme === "light" ? "☾" : "☀";
  try { localStorage.setItem("hydra-theme", theme); } catch {}
}

function toggleTheme() {
  applyTheme(document.documentElement.dataset.theme === "light" ? "dark" : "light");
}

// ── Init ──────────────────────────────────────────────────────────────────

(function init() {
  try { applyTheme(localStorage.getItem("hydra-theme") || "dark"); } catch { applyTheme("dark"); }
  wsConnect();
  loadJobs();
  setInterval(loadJobs, 10_000);
})();
