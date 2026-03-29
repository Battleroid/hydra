/* HLS Hydra — dashboard app.js */
"use strict";

const API = "/api/v1";

// Per-job speed history: { jobId: [{t, bps, totalBytes, elapsedS}] }
const jobSpeedHistory = {};

// Per-job start times (ISO string from server) and last WS activity (Date.now())
const jobStartTimes       = {};
const jobLastActivity     = {};
const jobPhase            = {};
const jobDownloadStartTimes = {};   // set when phase=downloading begins

// All jobs loaded from server; jobStatusFilter is the active tally-pill filter
let allJobs = [];
let jobStatusFilter = null;
let jobsPage = 0;
const JOBS_PAGE_SIZE = 50;

// Throttle per-job segment_done DOM updates: at most once per 300 ms
const _segThrottleLast    = {};   // jobId → last DOM update timestamp
const _segThrottleTimer   = {};   // jobId → pending setTimeout id
const _segThrottlePending = {};   // jobId → latest patch to apply

// Debounce tally updates: merge rapid bursts into a single repaint
let _tallyTimer = null;
function debouncedUpdateTally() {
  clearTimeout(_tallyTimer);
  _tallyTimer = setTimeout(updateJobStatsTally, 150);
}

// 1-second tick to update running job timers and stall indicators
setInterval(updateJobTimers, 1000);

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
    if (target === "downloads") { downloadsPage = 0; loadDownloads(); }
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
    // Reconcile state on (re)connect — we may have missed events
    loadJobs();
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

function handleWsEvent(evt) {
  const { type, job_id, status, segments_done, total_segments, message, error, data } = evt;
  const d = data || {};

  // Track activity timestamp for stall detection
  if (job_id) jobLastActivity[job_id] = Date.now();

  if (type === "job_status") {
    appendLog(`[${shortId(job_id)}] status → ${status}`, "event");
    // Record started_at when job begins running
    if (status === "running" && !jobStartTimes[job_id]) jobStartTimes[job_id] = new Date().toISOString();
    updateJobRow(job_id, { status, segments_done, total_segments });
    if (status === "done")   playJobSound("done");
    if (status === "failed") playJobSound("failed");
    // Refresh downloads tab automatically when a job finishes (stay on page 0)
    if (status === "done") {
      const panel = document.getElementById("tab-downloads");
      if (panel && panel.classList.contains("active")) { downloadsPage = 0; loadDownloads(); }
    }
  } else if (type === "segment_done") {
    // Record speed sample
    if (d.job_speed_bps != null) {
      if (!jobSpeedHistory[job_id]) jobSpeedHistory[job_id] = [];
      jobSpeedHistory[job_id].push({
        t: Date.now(),
        bps: d.job_speed_bps,
        totalBytes: d.job_total_bytes ?? 0,
        elapsedS: d.job_elapsed_s ?? 0,
      });
      if (jobSpeedHistory[job_id].length > 80) jobSpeedHistory[job_id].shift();
    }
    throttledUpdateJobRow(job_id, {
      segments_done: segments_done ?? d.pct,
      total_segments: total_segments ?? 100,
      job_speed_bps: d.job_speed_bps,
      job_total_bytes: d.job_total_bytes,
    });
    // Live-update open detail drawer
    if (openDetailId === job_id) _liveUpdateDetailSpeed(job_id);
  } else if (type === "job_health") {
    // Watchdog heartbeat — reset stall clock, job is alive
    jobLastActivity[job_id] = Date.now();
  } else if (type === "job_progress") {
    jobLastActivity[job_id] = Date.now();
    const phase = evt.phase || (evt.data && evt.data.phase);
    if (phase) {
      jobPhase[job_id] = phase;
      // Record when the actual download step begins for the elapsed timer
      if (phase === "downloading" && !jobDownloadStartTimes[job_id]) {
        jobDownloadStartTimes[job_id] = Date.now();
      }
      const phaseEl = document.getElementById(`phase-${job_id}`);
      if (phaseEl) phaseEl.textContent = phase;
    }
  } else if (type === "job_created") {
    // A new job was created — add it to the in-memory list and re-render
    const newJob = {
      id: job_id,
      url: evt.url || "",
      status: evt.status || "pending",
      created_at: evt.created_at || new Date().toISOString(),
      stream_url: null, stream_format: null, output_path: null,
      drm_protected: false, config: {}, started_at: null, ended_at: null,
      error_msg: null, total_segments: 0, segments_done: 0,
      total_bytes: 0, avg_speed_bps: 0, peak_speed_bps: 0, hidden: false,
    };
    // Only add if not already known (avoids duplicates from our own submit)
    if (!allJobs.find(j => j.id === job_id)) {
      allJobs.unshift(newJob);
      _renderFiltered();
    }
    appendLog(`[${shortId(job_id)}] created`, "event");
  } else if (type === "job_deleted") {
    allJobs = allJobs.filter(j => j.id !== job_id);
    const row = document.getElementById(`row-${job_id}`);
    if (row) row.remove();
    if (openDetailId === job_id) closeDetail();
    const vcard = document.getElementById(`vcard-${job_id}`);
    if (vcard) vcard.remove();
    delete jobSpeedHistory[job_id];
    delete jobStartTimes[job_id];
    delete jobLastActivity[job_id];
    delete jobPhase[job_id];
    delete jobDownloadStartTimes[job_id];
    debouncedUpdateTally();
  } else if (type === "error") {
    appendLog(`[${shortId(job_id)}] ERROR: ${error || message}`, "error");
    updateJobRow(job_id, { status: "failed" });
  } else if (message) {
    appendLog(message, "event");
  }
}

// ── Notification sounds ──────────────────────────────────────────────────

let _audioCtx = null;
function _getAudioCtx() {
  if (!_audioCtx) _audioCtx = new (window.AudioContext || window.webkitAudioContext)();
  return _audioCtx;
}

function playJobSound(type) {
  try {
    const ctx = _getAudioCtx();
    if (type === "done") {
      // Two short ascending tones
      [[440, 0], [660, 0.18]].forEach(([freq, delay]) => {
        const osc  = ctx.createOscillator();
        const gain = ctx.createGain();
        osc.connect(gain); gain.connect(ctx.destination);
        osc.type = "sine"; osc.frequency.value = freq;
        const t = ctx.currentTime + delay;
        gain.gain.setValueAtTime(0.25, t);
        gain.gain.exponentialRampToValueAtTime(0.001, t + 0.18);
        osc.start(t); osc.stop(t + 0.18);
      });
    } else if (type === "failed") {
      // Single descending tone
      const osc  = ctx.createOscillator();
      const gain = ctx.createGain();
      osc.connect(gain); gain.connect(ctx.destination);
      osc.type = "sine";
      osc.frequency.setValueAtTime(420, ctx.currentTime);
      osc.frequency.exponentialRampToValueAtTime(200, ctx.currentTime + 0.35);
      gain.gain.setValueAtTime(0.25, ctx.currentTime);
      gain.gain.exponentialRampToValueAtTime(0.001, ctx.currentTime + 0.35);
      osc.start(ctx.currentTime); osc.stop(ctx.currentTime + 0.35);
    }
  } catch (_) { /* AudioContext unavailable */ }
}

function setWsStatus(connected) {
  document.getElementById("ws-dot").classList.toggle("connected", connected);
  document.getElementById("ws-label").textContent = connected ? "Connected" : "Disconnected";
}

// ── Job detail state ─────────────────────────────────────────────────────

let openDetailId = null;

// ── Job timers and tally ─────────────────────────────────────────────────

function updateJobTimers() {
  const now = Date.now();
  document.querySelectorAll("tr[data-status='running'], tr[data-status='pending']").forEach(row => {
    const id = row.id.replace("row-", "");
    const timerEl = document.getElementById(`timer-${id}`);
    const stallEl = document.getElementById(`stall-${id}`);

    if (timerEl) {
      const dlStart = jobDownloadStartTimes[id];
      if (dlStart) {
        timerEl.textContent = "⬇ " + fmtDuration((now - dlStart) / 1000);
      } else {
        timerEl.textContent = ""; // phase label (extracting/parsing) shows instead
      }
    }

    if (stallEl) {
      const lastAct = jobLastActivity[id];
      if (!lastAct) { stallEl.textContent = ""; stallEl.className = "stall-warning"; return; }
      const idleSec = Math.floor((now - lastAct) / 1000);
      if (idleSec >= 300) {
        stallEl.textContent = "may be stalled";
        stallEl.className = "stall-warning stalled";
      } else if (idleSec >= 120) {
        stallEl.textContent = `idle ${idleSec}s`;
        stallEl.className = "stall-warning idle";
      } else {
        stallEl.textContent = "";
        stallEl.className = "stall-warning";
      }
    }
  });
}

function updateJobStatsTally() {
  const bar = document.getElementById("job-stats-bar");
  if (!bar) return;

  const counts = {};
  allJobs.forEach(j => { counts[j.status] = (counts[j.status] || 0) + 1; });

  const order = ["running", "pending", "done", "failed", "paused", "cancelled"];
  const icons  = { running: "▶", pending: "⧗", done: "✓", failed: "✗", paused: "⏸", cancelled: "⊘" };
  const parts  = order
    .filter(s => counts[s])
    .map(s => {
      const active = jobStatusFilter === s ? " active" : "";
      return `<span class="tally-pill ${s}${active}" onclick="toggleJobFilter('${s}')" title="Filter by ${s}">${icons[s]} ${counts[s]} ${s}</span>`;
    });

  bar.innerHTML = parts.join("");

  const retryAllBtn = document.getElementById("retry-all-btn");
  if (retryAllBtn) retryAllBtn.style.display = counts.failed ? "" : "none";
  const retryAllDoneBtn = document.getElementById("retry-all-done-btn");
  if (retryAllDoneBtn) retryAllDoneBtn.style.display = (counts.failed || counts.done) ? "" : "none";
}

function toggleJobFilter(status) {
  jobStatusFilter = (jobStatusFilter === status) ? null : status;
  jobsPage = 0;
  _renderFiltered();
}

// ── Jobs ─────────────────────────────────────────────────────────────────

function setSubmitMode(mode) {
  document.querySelectorAll(".submit-tab").forEach(t => t.classList.toggle("active", t.dataset.mode === mode));
  document.getElementById("mode-single").style.display = mode === "single" ? "" : "none";
  document.getElementById("mode-bulk").style.display   = mode === "bulk"   ? "" : "none";
}

function handleBulkFileLoad(event) {
  const file = event.target.files[0];
  if (!file) return;
  const reader = new FileReader();
  reader.onload = e => { document.getElementById("bulk-urls").value = e.target.result; };
  reader.readAsText(file);
  event.target.value = ""; // reset so the same file can be re-loaded
}

async function handleBulkSubmit() {
  const textarea  = document.getElementById("bulk-urls");
  const resultEl  = document.getElementById("bulk-result");
  const importBtn = textarea.closest("#mode-bulk").querySelector(".btn-primary");

  const urls = textarea.value
    .split("\n")
    .map(l => l.trim())
    .filter(l => l && !l.startsWith("#"));

  if (!urls.length) {
    resultEl.innerHTML = `<span class="error-inline">No URLs found.</span>`;
    return;
  }

  importBtn.disabled = true;
  resultEl.innerHTML = `<span style="color:var(--text-muted)">Queuing ${urls.length} URL(s)…</span>`;

  try {
    const config = {};
    if (getChecked("bulk-force-proxy")) config.force_proxy = true;
    const results = await apiFetch("/jobs/batch", {
      method: "POST",
      body: JSON.stringify({ urls, config }),
    });

    const ok   = results.filter(r => r.job_id);
    const fail = results.filter(r => r.error);
    const errHtml = fail.length
      ? `<details class="bulk-errors"><summary>${fail.length} failed</summary>${
          fail.map(r => `<div class="bulk-error-row"><code>${escHtml(r.url)}</code><span>${escHtml(r.error)}</span></div>`).join("")
        }</details>`
      : "";

    resultEl.innerHTML = `
      <div class="bulk-result-summary">
        <span style="color:var(--color-done)">✓ ${ok.length} job(s) queued</span>
        ${fail.length ? `<span style="color:var(--color-failed)">· ${fail.length} failed</span>` : ""}
      </div>${errHtml}`;

    textarea.value = "";
    // WS job_created events will add new rows automatically
  } catch (err) {
    resultEl.innerHTML = `<span class="error-inline">Import failed: ${escHtml(err.message)}</span>`;
  } finally {
    importBtn.disabled = false;
  }
}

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
    const config = {};
    if (getChecked("submit-force-proxy")) config.force_proxy = true;
    const createRes = await apiFetch("/jobs", {
      method: "POST",
      body: JSON.stringify({ url, config }),
    });
    appendLog(`Created job ${shortId(createRes.id)} for ${url}`, "success");

    await apiFetch(`/jobs/${createRes.id}/start`, { method: "POST" });
    appendLog(`Started job ${shortId(createRes.id)}`, "success");
    document.getElementById("url-input").value = "";
  } catch (err) {
    errEl.textContent = err.message;
    appendLog(`Submit error: ${err.message}`, "error");
  } finally {
    btn.disabled = false;
  }
}

async function loadJobs(page) {
  if (page !== undefined) jobsPage = page;
  try {
    const jobs = await apiFetch("/jobs?limit=500");
    renderJobsTable(jobs);
  } catch (err) {
    appendLog(`Failed to load jobs: ${err.message}`, "error");
  }
}

async function pauseJob(id) {
  try {
    await apiFetch(`/jobs/${id}/pause`, { method: "POST" });
    appendLog(`Paused job ${shortId(id)}`, "event");
    // WS event will update the row
  } catch (err) {
    appendLog(`Pause error: ${err.message}`, "error");
  }
}

async function cancelJob(id) {
  if (!confirm(`Cancel job ${shortId(id)}?`)) return;
  try {
    await apiFetch(`/jobs/${id}/cancel`, { method: "POST" });
    appendLog(`Cancelled job ${shortId(id)}`, "event");
    // WS event will update the row
  } catch (err) {
    appendLog(`Cancel error: ${err.message}`, "error");
  }
}

async function retryJob(id) {
  try {
    await apiFetch(`/jobs/${id}/retry`, { method: "POST" });
    appendLog(`Retrying job ${shortId(id)}`, "event");
    // WS events (job_status → pending → running) will update the row
  } catch (err) {
    appendLog(`Retry error: ${err.message}`, "error");
  }
}

async function retryAllFailed(includeDone = false) {
  const retryable = allJobs.filter(j => j.status === "failed" || (includeDone && j.status === "done"));
  if (!retryable.length) return;
  const label = includeDone ? "failed + completed" : "failed";
  if (!confirm(`Retry all ${retryable.length} ${label} job(s)?`)) return;
  const btn = document.getElementById("retry-all-btn");
  if (btn) btn.disabled = true;
  try {
    await Promise.all(retryable.map(j =>
      apiFetch(`/jobs/${j.id}/retry`, { method: "POST" }).catch(() => {})
    ));
    appendLog(`Retried ${retryable.length} ${label} job(s)`, "event");
    // WS events will update individual rows as jobs restart
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function deleteJob(id) {
  if (!confirm(`Delete job ${shortId(id)} and all its files? This cannot be undone.`)) return;
  try {
    await apiFetch(`/jobs/${id}`, { method: "DELETE" });
    appendLog(`Deleted job ${shortId(id)}`, "event");
    if (openDetailId === id) closeDetail();
    const row = document.getElementById(`row-${id}`);
    if (row) row.remove();
    const vcard = document.getElementById(`vcard-${id}`);
    if (vcard) vcard.remove();
    delete jobSpeedHistory[id];
    delete jobStartTimes[id];
    delete jobLastActivity[id];
    delete jobPhase[id];
    delete jobDownloadStartTimes[id];
    allJobs = allJobs.filter(j => j.id !== id);
    updateJobStatsTally();
  } catch (err) {
    appendLog(`Delete error: ${err.message}`, "error");
  }
}

function renderJobsTable(jobs) {
  allJobs = jobs || [];
  _renderFiltered();
}

function _renderFiltered() {
  const tbody = document.getElementById("jobs-tbody");
  const filtered = jobStatusFilter
    ? allJobs.filter(j => j.status === jobStatusFilter)
    : allJobs;

  filtered.sort((a, b) => new Date(b.created_at) - new Date(a.created_at));

  // Clamp page to valid range
  const totalPages = Math.max(1, Math.ceil(filtered.length / JOBS_PAGE_SIZE));
  if (jobsPage >= totalPages) jobsPage = totalPages - 1;

  const page = filtered.slice(jobsPage * JOBS_PAGE_SIZE, (jobsPage + 1) * JOBS_PAGE_SIZE);

  if (!page.length) {
    closeDetail();
    const msg = jobStatusFilter
      ? `No ${jobStatusFilter} jobs.`
      : "No jobs yet. Submit a URL above to get started.";
    tbody.innerHTML = `<tr id="empty-row"><td colspan="6" class="empty-cell">${escHtml(msg)}</td></tr>`;
    _renderJobsPagination(filtered.length, totalPages);
    updateJobStatsTally();
    return;
  }

  // Seed start times
  page.forEach(j => {
    if ((j.status === "running" || j.status === "pending") && j.started_at) {
      jobStartTimes[j.id] = j.started_at;
    }
  });

  // Preserve open detail across re-renders
  const savedDetailId   = openDetailId;
  const savedDetailEl   = savedDetailId ? document.getElementById(`detail-${savedDetailId}`) : null;
  const savedDetailHtml = savedDetailEl ? savedDetailEl.outerHTML : null;

  tbody.innerHTML = page.map(buildJobRow).join("");

  if (savedDetailId && savedDetailHtml) {
    const jobRow = document.getElementById(`row-${savedDetailId}`);
    if (jobRow) {
      jobRow.classList.add("row-expanded");
      jobRow.insertAdjacentHTML("afterend", savedDetailHtml);
    } else {
      openDetailId = null;
    }
  }

  _renderJobsPagination(filtered.length, totalPages);
  updateJobStatsTally();
}

function _renderJobsPagination(total, totalPages) {
  const bar = document.getElementById("jobs-pagination");
  if (!bar) return;
  if (totalPages <= 1) { bar.innerHTML = ""; return; }
  const showing = `${jobsPage * JOBS_PAGE_SIZE + 1}–${Math.min((jobsPage + 1) * JOBS_PAGE_SIZE, total)} of ${total}`;
  bar.innerHTML = `
    <button class="btn btn-sm" onclick="loadJobs(${jobsPage - 1})" ${jobsPage === 0 ? "disabled" : ""}>Prev</button>
    <span class="page-label">${showing}</span>
    <button class="btn btn-sm" onclick="loadJobs(${jobsPage + 1})" ${jobsPage >= totalPages - 1 ? "disabled" : ""}>Next</button>
  `;
}

function buildJobRow(job) {
  const isPaused  = job.status === "paused";
  const isRunning = job.status === "running" || job.status === "pending";
  const isDone    = ["done","failed","cancelled"].includes(job.status);

  const pauseBtn = (isRunning || isPaused)
    ? `<button class="btn btn-sm" onclick="event.stopPropagation();pauseJob('${job.id}')">${isPaused ? "Resume" : "Pause"}</button> `
    : "";
  const cancelBtn = !isDone
    ? `<button class="btn btn-sm btn-danger" onclick="event.stopPropagation();cancelJob('${job.id}')">Cancel</button> `
    : "";
  const retryBtn = (job.status === "failed" || job.status === "done")
    ? `<button class="btn btn-sm" onclick="event.stopPropagation();retryJob('${job.id}')">Retry</button> `
    : "";
  const deleteBtn = `<button class="btn btn-sm btn-danger" onclick="event.stopPropagation();deleteJob('${job.id}')">Del</button>`;

  const progressHtml = job.segments_done != null
    ? buildMiniProgress(job.segments_done, job.total_segments)
    : "";
  const errorHtml = (job.status === "failed" && job.error_msg)
    ? `<span class="error-inline" title="${escHtml(job.error_msg)}">${escHtml(truncate(job.error_msg, 80))}</span>`
    : "";

  // Active timer + stall indicator for running/pending jobs
  const timerHtml = isRunning
    ? `<span class="job-phase" id="phase-${job.id}">${jobPhase[job.id] || ""}</span><span class="job-timer" id="timer-${job.id}"></span><span class="stall-warning" id="stall-${job.id}"></span>`
    : "";

  const history = jobSpeedHistory[job.id] || [];
  const lastSample = history[history.length - 1];
  const rateHtml = lastSample
    ? `<span class="speed-badge">${formatSpeed(lastSample.bps)}</span><span class="speed-size">${fmtBytes(lastSample.totalBytes)}</span>`
    : `<span class="speed-badge" style="color:var(--text-muted)">—</span>`;

  return `
  <tr id="row-${job.id}" class="row-clickable" data-status="${job.status}" onclick="toggleDetail('${job.id}')">
    <td class="col-id" title="${job.id}">${shortId(job.id)}</td>
    <td class="col-url" title="${escHtml(job.url)}">${escHtml(truncate(job.url, 60))}</td>
    <td class="col-status">${statusBadge(job.status)}${progressHtml}${errorHtml}${timerHtml}</td>
    <td class="col-rate" id="rate-${job.id}">${rateHtml}</td>
    <td class="col-created">${formatDate(job.created_at)}</td>
    <td class="col-actions">${pauseBtn}${cancelBtn}${retryBtn}${deleteBtn}</td>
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

function throttledUpdateJobRow(jobId, patch) {
  const now  = Date.now();
  const last = _segThrottleLast[jobId] || 0;
  const wait = 300 - (now - last);

  if (wait <= 0) {
    // Enough time has passed — update immediately
    _segThrottleLast[jobId] = now;
    delete _segThrottlePending[jobId];
    updateJobRow(jobId, patch);
  } else {
    // Coalesce into a single deferred update
    _segThrottlePending[jobId] = patch;
    if (!_segThrottleTimer[jobId]) {
      _segThrottleTimer[jobId] = setTimeout(() => {
        delete _segThrottleTimer[jobId];
        _segThrottleLast[jobId] = Date.now();
        const p = _segThrottlePending[jobId];
        delete _segThrottlePending[jobId];
        if (p) updateJobRow(jobId, p);
      }, wait);
    }
  }
}

function updateJobRow(jobId, patch) {
  // Always sync allJobs in memory so tally stays accurate even for off-page rows
  const jobIdx = allJobs.findIndex(j => j.id === jobId);
  if (patch.status !== undefined && jobIdx !== -1) {
    allJobs[jobIdx] = { ...allJobs[jobIdx], status: patch.status };
  }

  const row = document.getElementById(`row-${jobId}`);
  if (!row) {
    // Row is on a different page — update tally only, no table rebuild
    if (patch.status !== undefined) debouncedUpdateTally();
    return;
  }

  if (patch.status !== undefined) {
    row.dataset.status = patch.status;
    const sc = row.querySelector(".col-status");
    const isPaused  = patch.status === "paused";
    const isRunning = patch.status === "running" || patch.status === "pending";
    const isDone    = ["done","failed","cancelled"].includes(patch.status);
    if (sc) {
      const progressEl = sc.querySelector(".progress-mini-wrap");
      const errorEl    = sc.querySelector(".error-inline");
      const timerHtml  = isRunning
        ? `<span class="job-phase" id="phase-${jobId}">${jobPhase[jobId] || ""}</span><span class="job-timer" id="timer-${jobId}"></span><span class="stall-warning" id="stall-${jobId}"></span>`
        : "";
      sc.innerHTML = statusBadge(patch.status)
        + (progressEl ? progressEl.outerHTML : "")
        + (errorEl    ? errorEl.outerHTML    : "")
        + timerHtml;
    }
    // Track start time when job enters running state
    if (patch.status === "running" && !jobStartTimes[jobId]) {
      jobStartTimes[jobId] = new Date().toISOString();
    }
    const ac = row.querySelector(".col-actions");
    if (ac) {
      ac.innerHTML =
        (isRunning || isPaused ? `<button class="btn btn-sm" onclick="event.stopPropagation();pauseJob('${jobId}')">${isPaused ? "Resume" : "Pause"}</button> ` : "") +
        (!isDone ? `<button class="btn btn-sm btn-danger" onclick="event.stopPropagation();cancelJob('${jobId}')">Cancel</button> ` : "") +
        (isDone || patch.status === "failed" ? `<button class="btn btn-sm" onclick="event.stopPropagation();retryJob('${jobId}')">Retry</button> ` : "") +
        `<button class="btn btn-sm btn-danger" onclick="event.stopPropagation();deleteJob('${jobId}')">Del</button>`;
    }
    debouncedUpdateTally();
  }

  if (patch.segments_done != null) {
    const sc = row.querySelector(".col-status");
    if (sc) {
      const html = buildMiniProgress(patch.segments_done, patch.total_segments);
      const existing = sc.querySelector(".progress-mini-wrap");
      if (existing) existing.outerHTML = html; else sc.insertAdjacentHTML("beforeend", html);
    }
  }

  if (patch.job_speed_bps != null) {
    const rc = document.getElementById(`rate-${jobId}`);
    if (rc) {
      rc.innerHTML = `<span class="speed-badge">${formatSpeed(patch.job_speed_bps)}</span>`
        + (patch.job_total_bytes != null ? `<span class="speed-size">${fmtBytes(patch.job_total_bytes)}</span>` : "");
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
  detailTr.innerHTML = `<td colspan="6"><div class="detail-panel"><span style="color:var(--text-muted)">Loading…</span></div></td>`;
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

  // Segment counts + grid (with per-segment speed in tooltip)
  const counts = {};
  for (const s of segments) counts[s.state] = (counts[s.state] || 0) + 1;
  const countStr = Object.entries(counts).map(([st, n]) => `${n} ${st}`).join(" · ") || "none";

  // Compute total downloaded bytes from segments
  const totalSegBytes = segments.reduce((acc, s) => acc + (s.bytes_downloaded || 0), 0);

  const segGridHtml = segments.length > 0
    ? `<div class="seg-grid">${segments.map(s => {
        const tip = [
          `#${s.index} — ${s.state}`,
          s.proxy_used ? `via ${s.proxy_used}` : null,
          s.bytes_downloaded ? fmtBytes(s.bytes_downloaded) : null,
        ].filter(Boolean).join(" · ");
        return `<span class="seg-dot seg-${s.state}" title="${escHtml(tip)}"></span>`;
      }).join("")}</div>`
    : `<span class="detail-empty">No segments yet.</span>`;

  // Speed stats + sparkline
  const history = jobSpeedHistory[jobId] || [];
  const speedStatsHtml = _buildSpeedStats(jobId, history, totalSegBytes, job);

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

  const filename = job.output_path ? job.output_path.split("/").pop() : "output";
  const isDone = job.status === "done" && job.output_path;

  const downloadBtn = isDone
    ? `<a class="btn btn-sm" href="${API}/jobs/${jobId}/download">Download</a>` : "";
  const playBtn = isDone
    ? `<button class="btn btn-sm" onclick="openPlayer('${jobId}','${escHtml(filename)}')">Play</button>` : "";
  const retryBtn = (job.status === "done" || job.status === "failed")
    ? `<button class="btn btn-sm" onclick="retryJob('${jobId}')">Retry</button>` : "";

  // Media row: preview thumbnail + inline action buttons (always shown for done jobs)
  let mediaRowHtml = "";
  if (isDone) {
    mediaRowHtml = `
      <div class="detail-media-row">
        <div class="detail-preview">
          <img src="${API}/jobs/${jobId}/preview" onerror="_previewImgError(this)" alt="preview" />
        </div>
        <div class="detail-media-actions">${playBtn}${downloadBtn}${retryBtn}</div>
      </div>`;
  }

  // Persisted stats for completed jobs
  let persistedStatsHtml = "";
  if (job.total_bytes > 0 || job.avg_speed_bps > 0) {
    persistedStatsHtml = `
      <div class="speed-stats-row" style="margin-bottom:0.5rem">
        <div class="speed-stat"><span class="speed-stat-label">Total</span><span class="speed-stat-value">${fmtBytes(job.total_bytes)}</span></div>
        <div class="speed-stat"><span class="speed-stat-label">Avg Speed</span><span class="speed-stat-value">${formatSpeed(job.avg_speed_bps)}</span></div>
        <div class="speed-stat"><span class="speed-stat-label">Segments</span><span class="speed-stat-value">${job.segments_done}/${job.total_segments}</span></div>
      </div>`;
  }

  return `
    <div class="detail-header">
      <span class="detail-header-id">${shortId(jobId)}</span>
      <div class="detail-header-actions">
        ${!isDone ? retryBtn : ""}
        <button class="btn btn-sm" onclick="loadJobDetail('${jobId}')">Refresh</button>
        <button class="btn btn-sm btn-danger" onclick="deleteJob('${jobId}')">Delete</button>
        <button class="btn btn-sm" onclick="closeDetail()">Close</button>
      </div>
    </div>
    ${mediaRowHtml}
    ${persistedStatsHtml}
    ${speedStatsHtml}
    <div class="detail-body">
      <div class="detail-left">
        <table class="detail-meta-table">${metaRows.map(([k, v]) =>
          `<tr><th>${escHtml(k)}</th><td>${v}</td></tr>`
        ).join("")}</table>
      </div>
      <div class="detail-right">
        <div class="seg-grid-wrap"><h3>Segments (${countStr})</h3>${segGridHtml}</div>
        <div class="seg-grid-wrap"><h3>Proxy Usage</h3>${proxyStatsHtml}</div>
      </div>
    </div>
    <div class="seg-grid-wrap" style="margin-top:0.5rem"><h3>Logs (${logs.length})</h3>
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
  if (!n || n < 0) return "0 B";
  if (n < 1024) return `${n} B`;
  if (n < 1048576) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1073741824) return `${(n / 1048576).toFixed(1)} MB`;
  return `${(n / 1073741824).toFixed(2)} GB`;
}

function formatSpeed(bps) {
  if (!bps || bps <= 0) return "—";
  if (bps >= 1_048_576) return `${(bps / 1_048_576).toFixed(1)} MB/s`;
  if (bps >= 1_024)     return `${(bps / 1_024).toFixed(0)} KB/s`;
  return `${Math.round(bps)} B/s`;
}

function fmtDuration(s) {
  if (!s || s <= 0) return "—";
  if (s < 60)  return `${Math.round(s)}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m ${Math.round(s % 60)}s`;
  return `${Math.floor(s / 3600)}h ${Math.floor((s % 3600) / 60)}m`;
}

// ── Speed stats + sparkline (detail drawer) ───────────────────────────────

function _buildSpeedStats(jobId, history, totalSegBytes, job) {
  const latest = history[history.length - 1];
  // Prefer WS-live data, fall back to persisted DB stats, then segment bytes
  const totalBytes = latest?.totalBytes ?? job.total_bytes ?? totalSegBytes;
  const elapsedS   = latest?.elapsedS;
  const curSpeed   = latest?.bps ?? 0;

  // Derive elapsed from timestamps if not from WS
  let elapsed = "—";
  if (elapsedS) {
    elapsed = fmtDuration(elapsedS);
  } else if (job.started_at && job.ended_at) {
    elapsed = fmtDuration((new Date(job.ended_at) - new Date(job.started_at)) / 1000);
  } else if (job.started_at && job.status === "running") {
    elapsed = fmtDuration((Date.now() - new Date(job.started_at)) / 1000);
  }

  // Average speed: from live history, or from persisted avg_speed_bps
  let avgSpeed = 0;
  if (history.length >= 2) {
    const spanMs = history[history.length - 1].t - history[0].t;
    if (spanMs > 0) avgSpeed = (totalBytes / (spanMs / 1000));
  }
  if (!avgSpeed && job.avg_speed_bps) avgSpeed = job.avg_speed_bps;

  const peakSpeed = history.length > 0
    ? Math.max(...history.map(h => h.bps))
    : (job.peak_speed_bps || 0);

  const statsHtml = `
    <div class="speed-stats-row" id="speed-stats-${jobId}">
      <div class="speed-stat">
        <span class="speed-stat-label">Current</span>
        <span class="speed-stat-value">${formatSpeed(curSpeed)}</span>
      </div>
      <div class="speed-stat">
        <span class="speed-stat-label">Avg</span>
        <span class="speed-stat-value">${avgSpeed ? formatSpeed(avgSpeed) : "—"}</span>
      </div>
      <div class="speed-stat">
        <span class="speed-stat-label">Peak</span>
        <span class="speed-stat-value">${peakSpeed ? formatSpeed(peakSpeed) : "—"}</span>
      </div>
      <div class="speed-stat">
        <span class="speed-stat-label">Downloaded</span>
        <span class="speed-stat-value">${totalBytes ? fmtBytes(totalBytes) : "—"}</span>
      </div>
      <div class="speed-stat">
        <span class="speed-stat-label">Elapsed</span>
        <span class="speed-stat-value">${elapsed}</span>
      </div>
    </div>`;

  const peakLabel = peakSpeed ? `peak: ${formatSpeed(peakSpeed)}` : (history.length === 0 && job.status !== "running" ? "no live data" : "");
  const chartHtml = `
    <div class="speed-chart-wrap" id="speed-chart-${jobId}">
      <div class="speed-chart-label">
        <span>Download rate</span>
        <span>${peakLabel}</span>
      </div>
      ${renderSparkline(history, jobId)}
    </div>`;

  return statsHtml + chartHtml;
}

function _previewImgError(img) {
  img.parentElement.innerHTML = '<div class="detail-preview-placeholder">No preview</div>';
}

function renderSparkline(history, jobId) {
  const W = 500, H = 64, pad = 4;
  if (history.length < 2) {
    return `<svg class="sparkline" viewBox="0 0 ${W} ${H}">
      <line x1="${pad}" y1="${H/2}" x2="${W-pad}" y2="${H/2}" stroke="var(--border)" stroke-width="1" stroke-dasharray="4 4"/>
      <text x="50%" y="50%" dominant-baseline="middle" text-anchor="middle" fill="var(--text-muted)" font-size="11" font-family="monospace">no data — chart updates live during download</text>
    </svg>`;
  }

  const vals = history.map(h => h.bps);
  const maxV = Math.max(...vals) || 1;

  const pts = vals.map((v, i) => {
    const x = pad + (i / (vals.length - 1)) * (W - pad * 2);
    const y = pad + (1 - v / maxV) * (H - pad * 2);
    return [x.toFixed(1), y.toFixed(1)];
  });

  const polyPts   = pts.map(p => p.join(",")).join(" ");
  const areaFirst = `${pts[0][0]},${H - pad}`;
  const areaLast  = `${pts[pts.length - 1][0]},${H - pad}`;
  const areaPts   = `${areaFirst} ${polyPts} ${areaLast}`;
  const gradId    = `sg-${jobId}`;

  return `<svg class="sparkline" viewBox="0 0 ${W} ${H}" preserveAspectRatio="none">
    <defs>
      <linearGradient id="${gradId}" x1="0" y1="0" x2="0" y2="1">
        <stop offset="0%" stop-color="var(--accent)" stop-opacity="0.35"/>
        <stop offset="100%" stop-color="var(--accent)" stop-opacity="0"/>
      </linearGradient>
    </defs>
    <polygon points="${areaPts}" fill="url(#${gradId})"/>
    <polyline points="${polyPts}" fill="none" stroke="var(--accent)" stroke-width="2" stroke-linejoin="round" stroke-linecap="round"/>
  </svg>`;
}

function _liveUpdateDetailSpeed(jobId) {
  const statsEl = document.getElementById(`speed-stats-${jobId}`);
  const chartEl = document.getElementById(`speed-chart-${jobId}`);
  const history = jobSpeedHistory[jobId] || [];
  if (!statsEl && !chartEl) return;

  const latest = history[history.length - 1];
  if (!latest) return;

  if (statsEl) {
    const curSpeedEl = statsEl.querySelector(".speed-stat:nth-child(1) .speed-stat-value");
    const totalEl    = statsEl.querySelector(".speed-stat:nth-child(3) .speed-stat-value");
    const elapsedEl  = statsEl.querySelector(".speed-stat:nth-child(4) .speed-stat-value");
    if (curSpeedEl) curSpeedEl.textContent = formatSpeed(latest.bps);
    if (totalEl)    totalEl.textContent    = fmtBytes(latest.totalBytes);
    if (elapsedEl && latest.elapsedS) elapsedEl.textContent = fmtDuration(latest.elapsedS);
  }

  if (chartEl && history.length >= 2) {
    const labelEl = chartEl.querySelector(".speed-chart-label span:last-child");
    const peak = Math.max(...history.map(h => h.bps));
    if (labelEl) labelEl.textContent = `peak: ${formatSpeed(peak)}`;
    // Replace SVG via innerHTML on a wrapper to avoid detached-element issues
    const svgWrap = chartEl.querySelector("svg")?.parentElement ?? chartEl;
    const svgEl = chartEl.querySelector("svg");
    if (svgEl) {
      const newSvg = document.createElement("div");
      newSvg.innerHTML = renderSparkline(history, jobId);
      svgEl.replaceWith(newSvg.firstElementChild);
    }
  }
}

// ── Media player ─────────────────────────────────────────────────────────

function openPlayer(jobId, filename) {
  const overlay = document.getElementById("media-player-overlay");
  const video   = document.getElementById("media-player-video");
  document.getElementById("media-player-title").textContent = filename;
  video.src = `${API}/jobs/${jobId}/stream`;
  overlay.style.display = "flex";
  video.play().catch(() => {});
}

function closePlayer() {
  const overlay = document.getElementById("media-player-overlay");
  const video   = document.getElementById("media-player-video");
  video.pause();
  video.src = "";
  overlay.style.display = "none";
}

document.addEventListener("keydown", e => {
  if (e.key === "Escape") closePlayer();
});

// ── Downloads ────────────────────────────────────────────────────────────

const DL_PAGE_SIZE = 24;
let downloadsPage = 0;
let downloadsHasNext = false;

async function loadDownloads(page) {
  if (page !== undefined) downloadsPage = page;
  const offset = downloadsPage * DL_PAGE_SIZE;
  try {
    // Fetch one extra to detect next page
    const jobs = await apiFetch(`/jobs?status_filter=done&exclude_hidden=true&limit=${DL_PAGE_SIZE + 1}&offset=${offset}`);
    const list = jobs || [];
    downloadsHasNext = list.length > DL_PAGE_SIZE;
    renderDownloadsGrid(downloadsHasNext ? list.slice(0, DL_PAGE_SIZE) : list);
  } catch (err) {
    appendLog(`Failed to load downloads: ${err.message}`, "error");
  }
}

function renderDownloadsGrid(jobs) {
  const grid = document.getElementById("downloads-grid");
  if (!jobs || !jobs.length) {
    grid.innerHTML = `<p class="detail-empty">No completed downloads${downloadsPage > 0 ? " on this page" : " yet"}.</p>`;
    renderDownloadsPagination();
    return;
  }
  grid.innerHTML = jobs.map(buildVideoCard).join("");
  jobs.forEach(j => { loadPreview(j.id); loadMediaInfo(j.id); });
  renderDownloadsPagination();
}

function renderDownloadsPagination() {
  const bar = document.getElementById("downloads-pagination");
  if (!bar) return;
  if (downloadsPage === 0 && !downloadsHasNext) { bar.innerHTML = ""; return; }
  bar.innerHTML = `
    <button class="btn btn-sm" onclick="loadDownloads(${downloadsPage - 1})" ${downloadsPage === 0 ? "disabled" : ""}>Prev</button>
    <span class="page-label">Page ${downloadsPage + 1}</span>
    <button class="btn btn-sm" onclick="loadDownloads(${downloadsPage + 1})" ${!downloadsHasNext ? "disabled" : ""}>Next</button>
  `;
}

function buildVideoCard(job) {
  const filename = job.output_path ? job.output_path.split("/").pop() : "output";
  return `
<div class="video-card" id="vcard-${job.id}">
  <button class="card-delete btn-icon" onclick="event.stopPropagation();deleteJob('${job.id}')" title="Delete">x</button>
  <div class="preview-wrap" id="preview-${job.id}" onclick="openPlayer('${job.id}','${escHtml(filename)}')">
    <div class="preview-loading">...</div>
    <div class="play-overlay">&#9654;</div>
  </div>
  <div class="video-card-body">
    <div class="video-card-title" title="${escHtml(filename)}">${escHtml(filename)}</div>
    <div class="video-media-info" id="info-${job.id}"></div>
    <div class="video-card-actions">
      <a class="btn btn-sm" href="${API}/jobs/${job.id}/download" download="${escHtml(filename)}">DL</a>
      <button class="btn btn-sm" onclick="hideJob('${job.id}')">Hide</button>
    </div>
  </div>
</div>`.trim();
}

async function hideJob(id) {
  try {
    await apiFetch(`/jobs/${id}/hide`, { method: "POST" });
    const vcard = document.getElementById(`vcard-${id}`);
    if (vcard) vcard.remove();
    appendLog(`Hidden job ${shortId(id)} from downloads`, "event");
  } catch (err) {
    appendLog(`Hide error: ${err.message}`, "error");
  }
}

function loadPreview(jobId) {
  const wrap = document.getElementById(`preview-${jobId}`);
  if (!wrap || wrap.querySelector("img")) return;
  const img = new Image();
  img.onload = () => {
    // Replace loading text but keep the play overlay
    const loading = wrap.querySelector(".preview-loading");
    if (loading) loading.remove();
    wrap.insertBefore(img, wrap.querySelector(".play-overlay"));
  };
  img.onerror = () => {
    const loading = wrap.querySelector(".preview-loading");
    if (loading) loading.textContent = "No preview";
  };
  img.src = `${API}/jobs/${jobId}/preview`;
}

async function loadMediaInfo(jobId) {
  const el = document.getElementById(`info-${jobId}`);
  if (!el) return;
  try {
    const info = await apiFetch(`/jobs/${jobId}/media-info`);
    const parts = [];
    if (info.width && info.height)  parts.push(`${info.width}×${info.height}`);
    if (info.duration)               parts.push(fmtDuration(info.duration));
    if (info.file_size)              parts.push(fmtBytes(info.file_size));
    if (info.fps)                    parts.push(`${info.fps} fps`);
    const codecs = [info.video_codec, info.audio_codec].filter(Boolean).join(" / ");
    const line1 = parts.join(" · ");
    const line2 = codecs;
    el.innerHTML = (line1 ? `<span class="media-info-line">${escHtml(line1)}</span>` : "")
                 + (line2 ? `<span class="media-info-line">${escHtml(line2)}</span>` : "");
  } catch {
    // info not available — leave blank
  }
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
  const hClass = p.health > 0.6 ? "" : p.health > 0.3 ? "warn" : "bad";
  const source = p.cloud_provider
    ? `<span class="source-cloud">${p.cloud_provider}</span>`
    : `<span class="source-free">free</span>`;

  return `
  <tr>
    <td><code>${escHtml(p.ip)}:${p.port}</code></td>
    <td>${escHtml(p.proxy_type)}</td>
    <td>
      <span class="health-bar"><span class="health-fill ${hClass}" style="width:${pct}%"></span></span>
      ${pct}%
    </td>
    <td>${source}${p.region ? ` <span style="color:var(--text-muted)">${escHtml(p.region)}</span>` : ""}</td>
    <td>${p.successes}/${p.failures}</td>
    <td><button class="btn btn-sm btn-danger" onclick="deactivateProxy('${p.id}')">Remove</button></td>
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

const _TEMPLATE_SAMPLE = {
  id: "a1b2c3d4", title: "Example Video", uploader: "Channel Name",
  domain: "example.com", ext: "mp4", format: "hls",
};

function updateTemplatePreview() {
  const input = document.getElementById("set-output-template");
  const el    = document.getElementById("template-preview-val");
  if (!input || !el) return;
  const tmpl = input.value || "%(id)s/output.%(ext)s";
  const today = new Date();
  const dateStr = today.toISOString().slice(0, 10).replace(/-/g, "");
  const ts = Math.floor(today.getTime() / 1000);
  const preview = tmpl
    .replace(/%\(id\)s/g,        _TEMPLATE_SAMPLE.id)
    .replace(/%\(title\)s/g,     _TEMPLATE_SAMPLE.title)
    .replace(/%\(uploader\)s/g,  _TEMPLATE_SAMPLE.uploader)
    .replace(/%\(domain\)s/g,    _TEMPLATE_SAMPLE.domain)
    .replace(/%\(ext\)s/g,       _TEMPLATE_SAMPLE.ext)
    .replace(/%\(format\)s/g,    _TEMPLATE_SAMPLE.format)
    .replace(/%\(date\)s/g,      dateStr)
    .replace(/%\(timestamp\)s/g, ts);
  el.textContent = preview;
}

async function loadSettings() {
  try {
    const s = await apiFetch("/settings");
    applySettingsToForm(s);
  } catch (err) {
    appendLog(`Failed to load settings: ${err.message}`, "error");
  }
}

function applySettingsToForm(s) {
  setVal("set-output-template", s.output_template ?? "");
  setChecked("set-force-proxy", s.force_proxy ?? false);
  updateTemplatePreview();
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
    output_template:                   getVal("set-output-template") || undefined,
    force_proxy:                       getChecked("set-force-proxy"),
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
  if (icon) icon.textContent = theme === "light" ? "dark" : "light";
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
  // Safety reconciliation — WS events are the primary update mechanism;
  // this only catches anything missed due to brief disconnects.
  setInterval(loadJobs, 60_000);
})();
