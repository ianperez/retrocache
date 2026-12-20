import { SESSION_KEY, state } from "./state.js";
import { $, fmtInt, showAlert } from "./dom.js";
import { apiFetch, adminFetch, extractApiError } from "./api.js";
import { isPrewarmActive, renderPrewarmBlock, renderStats, loadHealthAndStats } from "./overview.js";

let lastPrewarmState = null;

export function setAdminLocked(msg, kind) {
  state.adminUnlocked = false;
  state.adminKey = "";
  sessionStorage.removeItem(SESSION_KEY);
  $("admin-key-input").value = "";
  $("admin-lock-badge").className = "badge badge-muted";
  $("admin-lock-badge").textContent = "Locked";
  $("admin-lock-btn").classList.add("hidden");
  $("admin-controls").classList.add("hidden");
  stopPrewarmPolling();
  showAlert($("admin-auth-msg"), msg || "", kind || "");
}

export function syncPrewarmUI(pw) {
  const data = pw || { state: "idle" };
  lastPrewarmState = data;
  renderPrewarmBlock(data, $("admin-prewarm-badge"), $("admin-prewarm-status"));
  renderPrewarmBlock(data, $("prewarm-state-badge"), $("prewarm-overview-body"));

  const active = isPrewarmActive(data);
  $("pw-start-btn").disabled = active || state.prewarmActionInFlight;
  const cancelBtn = $("pw-cancel-btn");
  cancelBtn.classList.toggle("hidden", !active);
  cancelBtn.disabled = state.prewarmActionInFlight;

  if (active) startPrewarmPolling();
  else stopPrewarmPolling();
}

export async function verifyAdminKey(candidateKey, silent) {
  const key = (candidateKey || "").trim();
  if (!key || state.adminVerifyInFlight) return;
  state.adminVerifyInFlight = true;
  const unlockBtn = $("admin-unlock-btn");
  if (unlockBtn) unlockBtn.disabled = true;

  try {
    const { resp, data } = await apiFetch("/v1/admin/status", {
      headers: { "X-API-Key": key },
    });
    if (resp.ok) {
      state.adminKey = key;
      state.adminUnlocked = true;
      sessionStorage.setItem(SESSION_KEY, key);
      $("admin-key-input").value = "";
      $("admin-lock-badge").className = "badge badge-ok";
      $("admin-lock-badge").textContent = "Unlocked";
      $("admin-lock-btn").classList.remove("hidden");
      $("admin-controls").classList.remove("hidden");
      showAlert($("admin-auth-msg"), silent ? "" : "Admin session unlocked for this browser tab.", "ok");
      if (data) renderStats(data);
      loadAdminPrewarmStatus();
      return;
    }
    if (resp.status === 403) {
      setAdminLocked("Admin endpoints are disabled because server.api_key (RETROCACHE_API_KEY) is not configured on the server.", "error");
    } else if (resp.status === 401) {
      setAdminLocked("Invalid Admin API key.", "error");
    } else {
      setAdminLocked(`Admin verification failed (HTTP ${resp.status}).`, "error");
    }
  } catch (e) {
    setAdminLocked(`Admin check failed: ${e.message}`, "error");
  } finally {
    state.adminVerifyInFlight = false;
    if (unlockBtn) unlockBtn.disabled = false;
  }
}

export async function loadAdminPrewarmStatus() {
  if (!state.adminUnlocked || state.prewarmStatusInFlight) return;
  state.prewarmStatusInFlight = true;
  try {
    const { resp, data, unauthorized } = await adminFetch("/v1/admin/prewarm", {}, () => {
      setAdminLocked("Admin session expired or rejected.", "error");
    });
    if (unauthorized || !state.adminUnlocked) return;
    if (resp.ok && data) syncPrewarmUI(data);
  } catch {
    // ignore transient poll error
  } finally {
    state.prewarmStatusInFlight = false;
  }
}

function startPrewarmPolling() {
  if (state.prewarmTimer) return;
  state.prewarmTimer = window.setInterval(() => {
    if (document.visibilityState === "visible" && state.adminUnlocked) {
      loadAdminPrewarmStatus();
    }
  }, 3000);
}

function stopPrewarmPolling() {
  if (state.prewarmTimer) {
    window.clearInterval(state.prewarmTimer);
    state.prewarmTimer = null;
  }
}

export function initAdminEvents() {
  const onRejected = () => setAdminLocked("Admin key rejected.", "error");

  $("admin-unlock-form").addEventListener("submit", (ev) => {
    ev.preventDefault();
    verifyAdminKey($("admin-key-input").value, false);
  });

  $("admin-lock-btn").addEventListener("click", () => {
    setAdminLocked("Admin session locked.", "ok");
  });

  $("sweep-btn").addEventListener("click", async () => {
    const btn = $("sweep-btn");
    const resBox = $("sweep-result");
    btn.disabled = true;
    showAlert(resBox, "", "");
    try {
      const { resp, data, unauthorized } = await adminFetch("/v1/admin/sweep", { method: "POST" }, onRejected);
      if (unauthorized) return;
      if (resp.ok && data) {
        showAlert(resBox, `Sweep complete: purged ${fmtInt(data.expired_rows_purged || 0)} expired rows, evicted ${fmtInt(data.blobs_evicted || 0)} media blobs.`, "ok");
        loadHealthAndStats();
      } else {
        showAlert(resBox, `Sweep failed: ${extractApiError(resp, data)}`, "error");
      }
    } catch (e) {
      showAlert(resBox, `Sweep failed: ${e.message}`, "error");
    } finally {
      btn.disabled = false;
    }
  });

  $("prewarm-form").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    if (state.prewarmActionInFlight) return;
    const msgBox = $("admin-prewarm-msg");
    const startBtn = $("pw-start-btn");
    state.prewarmActionInFlight = true;
    startBtn.disabled = true;
    showAlert(msgBox, "", "");

    const mediaRaw = ($("pw-media").value || "").trim();
    const payload = {
      mode: "missing_db",
      provider: $("pw-provider").value,
      system: $("pw-system").value,
      media_types: mediaRaw ? mediaRaw.split(",").map((s) => s.trim()).filter(Boolean) : [],
      limit: parseInt($("pw-limit").value, 10) || 0,
      daemon: $("pw-daemon").checked,
    };

    try {
      const { resp, data, unauthorized } = await adminFetch("/v1/admin/prewarm", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      }, onRejected);
      if (unauthorized) return;
      if (resp.ok && data) {
        showAlert(msgBox, `Pre-warm job ${data.job_id || ""} started.`, "ok");
        state.prewarmActionInFlight = false;
        syncPrewarmUI(data);
        return;
      }
      showAlert(msgBox, `Failed to start pre-warm: ${extractApiError(resp, data)}`, "error");
    } catch (e) {
      showAlert(msgBox, `Failed to start pre-warm: ${e.message}`, "error");
    } finally {
      state.prewarmActionInFlight = false;
      startBtn.disabled = isPrewarmActive(lastPrewarmState);
    }
  });

  $("pw-cancel-btn").addEventListener("click", async () => {
    if (state.prewarmActionInFlight) return;
    const msgBox = $("admin-prewarm-msg");
    const cancelBtn = $("pw-cancel-btn");
    state.prewarmActionInFlight = true;
    cancelBtn.disabled = true;

    try {
      const { resp, data, unauthorized } = await adminFetch("/v1/admin/prewarm", { method: "DELETE" }, onRejected);
      if (unauthorized) return;
      if (resp.ok && data && data.status) {
        showAlert(msgBox, data.canceled ? "Pre-warm job cancellation requested." : "No active job to cancel.", "ok");
        state.prewarmActionInFlight = false;
        syncPrewarmUI(data.status);
        return;
      }
      showAlert(msgBox, `Failed to cancel pre-warm: ${extractApiError(resp, data)}`, "error");
    } catch (e) {
      showAlert(msgBox, `Cancel failed: ${e.message}`, "error");
    } finally {
      state.prewarmActionInFlight = false;
      cancelBtn.disabled = false;
    }
  });
}
