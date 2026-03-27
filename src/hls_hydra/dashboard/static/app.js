/* HLS Hydra — dashboard app.js */
"use strict";

const API_BASE = "/api/v1";

// ── WebSocket ──────────────────────────────────────────────────────────────

let ws = null;
let wsReconnectTimer = null;
const WS_RECONNECT_MS = 4000;

function wsConnect() {
  const proto = location.protocol === "https:" ? "wss" : "ws";
  const url = `${proto}://${location.host}/ws/events`;

  ws = new WebSocket(url);

  ws.addEventListener("open", () => {
    setWsStatus(true);
    appendLog("WebSocket connected.", "success");
    if (wsReconnectTimer) { clearTimeout(wsReconnectTimer); wsReconnectTimer = null; }
  });

  ws.addEventListener("close", () => {
    setWsStatus(false);
    appendLog("WebSocket disconnected. Reconnecting…", "error");
    wsReconnectTimer = setTimeout(wsConnect, WS_RECONNECT_MS);
  });

  ws.addEventListener("error", () => {
    appendLog("WebSocket error.", "error");
  });

  ws.addEventListener("message", (evt) => {
    let data;
    try { data = JSON.parse(evt.data); } catch { return; }
    handleWsEvent(data);
  });
}

function handleWsEvent(data) {
  const { type, job_id, status, segments_done, total_segments, message, error } = data;

  if (type === "job_status") {
    appendLog(`[${shortId(job_id)}] status → ${status}${segments_done != null ? ` (${segments_done}/${total_segments ?? "?"} segs)` : ""}`, "event");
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
  const dot = document.getElementById("ws-dot");
  const label = document.getElementById("ws-label");
  if (connected) {
    dot.classList.add("connected");
    label.textContent = "Connected";
  } else {
    dot.classList.remove("connected");
    label.textContent = "Disconnected";
  }
}

// ── Job API ────────────────────────────────────────────────────────────────

async function submitJob(url) {
  const btn = document.getElementById("submit-btn");
  const errEl = document.getElementById("form-error");
  btn.disabled = true;
  errEl.textContent = "";

  try {
    const createRes = await fetch(`${API_BASE}/jobs`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ url }),
    });

    if (!createRes.ok) {
      const body = await createRes.json().catch(() => ({}));
      throw new Error(body.detail || `Create failed: ${createRes.status}`);
    }

    const job = await createRes.json();
    appendLog(`Created job ${shortId(job.id)} for ${url}`, "success");

    const startRes = await fetch(`${API_BASE}/jobs/${job.id}/start`, { method: "POST" });
    if (!startRes.ok) {
      const body = await startRes.json().catch(() => ({}));
      throw new Error(body.detail || `Start failed: ${startRes.status}`);
    }

    appendLog(`Started job ${shortId(job.id)}`, "success");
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
    const res = await fetch(`${API_BASE}/jobs`);
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    const jobs = await res.json();
    renderJobsTable(jobs);
  } catch (err) {
    appendLog(`Failed to load jobs: ${err.message}`, "error");
  }
}

async function pauseJob(id) {
  try {
    const res = await fetch(`${API_BASE}/jobs/${id}/pause`, { method: "POST" });
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    appendLog(`Paused job ${shortId(id)}`, "event");
    await loadJobs();
  } catch (err) {
    appendLog(`Pause error: ${err.message}`, "error");
  }
}

async function cancelJob(id) {
  if (!confirm(`Cancel job ${shortId(id)}? This cannot be undone.`)) return;
  try {
    const res = await fetch(`${API_BASE}/jobs/${id}`, { method: "DELETE" });
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    appendLog(`Cancelled job ${shortId(id)}`, "event");
    await loadJobs();
  } catch (err) {
    appendLog(`Cancel error: ${err.message}`, "error");
  }
}

// ── Rendering ──────────────────────────────────────────────────────────────

function renderJobsTable(jobs) {
  const tbody = document.getElementById("jobs-tbody");

  if (!jobs || jobs.length === 0) {
    tbody.innerHTML = `<tr id="empty-row"><td colspan="5">No jobs yet. Submit a URL above to get started.</td></tr>`;
    return;
  }

  // Sort newest first
  jobs.sort((a, b) => new Date(b.created_at) - new Date(a.created_at));

  tbody.innerHTML = jobs.map(job => buildJobRow(job)).join("");
}

function buildJobRow(job) {
  const segInfo = job.segments_done != null
    ? ` <span style="font-size:0.78rem;color:var(--text-muted)">(${job.segments_done}/${job.total_segments ?? "?"})</span>`
    : "";
  const isPaused   = job.status === "paused";
  const isRunning  = job.status === "running" || job.status === "pending";
  const isDone     = job.status === "done" || job.status === "failed" || job.status === "cancelled";

  const pauseBtn = (isRunning || isPaused)
    ? `<button class="btn-sm" onclick="pauseJob('${job.id}')">${isPaused ? "Resume" : "Pause"}</button>`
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
  if (!row) {
    // Row not present yet — reload table
    loadJobs();
    return;
  }

  if (patch.status !== undefined) {
    const statusCell = row.querySelector(".col-status");
    if (statusCell) {
      // Preserve segment info if present
      const existing = statusCell.querySelector("span");
      const segSpan = existing ? existing.outerHTML : "";
      statusCell.innerHTML = statusBadge(patch.status) + segSpan;
    }
    // Refresh action buttons based on new status
    const actionsCell = row.querySelector(".col-actions");
    if (actionsCell) {
      const isPaused  = patch.status === "paused";
      const isRunning = patch.status === "running" || patch.status === "pending";
      const isDone    = patch.status === "done" || patch.status === "failed" || patch.status === "cancelled";
      const pauseBtn  = (isRunning || isPaused)
        ? `<button class="btn-sm" onclick="pauseJob('${jobId}')">${isPaused ? "Resume" : "Pause"}</button>`
        : "";
      const cancelBtn = !isDone
        ? `<button class="btn-sm danger" onclick="cancelJob('${jobId}')">Cancel</button>`
        : "";
      actionsCell.innerHTML = pauseBtn + cancelBtn;
    }
  }

  if (patch.segments_done != null) {
    const statusCell = row.querySelector(".col-status");
    if (statusCell) {
      let segSpan = statusCell.querySelector("span");
      const total = patch.total_segments ?? (segSpan ? segSpan.dataset.total : "?");
      const html = ` <span style="font-size:0.78rem;color:var(--text-muted)" data-total="${total}">(${patch.segments_done}/${total})</span>`;
      if (segSpan) {
        segSpan.outerHTML = html;
      } else {
        statusCell.insertAdjacentHTML("beforeend", html);
      }
    }
  }
}

function statusBadge(status) {
  return `<span class="badge badge-${status}">${status}</span>`;
}

// ── Log panel ──────────────────────────────────────────────────────────────

function appendLog(msg, cls = "log-line") {
  const panel = document.getElementById("log-panel");
  const line = document.createElement("div");
  line.className = `log-line ${cls}`;
  const ts = new Date().toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
  line.textContent = `[${ts}] ${msg}`;
  panel.appendChild(line);
  panel.scrollTop = panel.scrollHeight;

  // Keep log bounded
  while (panel.children.length > 300) {
    panel.removeChild(panel.firstChild);
  }
}

function clearLog() {
  document.getElementById("log-panel").innerHTML = "";
}

// ── Helpers ────────────────────────────────────────────────────────────────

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
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

function formatDate(iso) {
  if (!iso) return "–";
  const d = new Date(iso);
  if (isNaN(d)) return iso;
  return d.toLocaleString([], {
    month: "short", day: "numeric",
    hour: "2-digit", minute: "2-digit",
  });
}

// ── Form handler ───────────────────────────────────────────────────────────

function handleSubmit(event) {
  event.preventDefault();
  const url = document.getElementById("url-input").value.trim();
  if (url) submitJob(url);
}

// ── Init ───────────────────────────────────────────────────────────────────

(function init() {
  wsConnect();
  loadJobs();

  // Auto-refresh every 10 seconds
  setInterval(loadJobs, 10_000);
})();
