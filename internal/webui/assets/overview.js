import { state, hasOwn, formatSourceLabel } from "./state.js";
import { $, el, fmtInt, fmtBytes, fmtUnix, showAlert, renderKvList, renderProgressBar } from "./dom.js";
import { apiFetch } from "./api.js";

let prewarmSyncHook = null;

export function setOverviewHooks({ onPrewarmSync } = {}) {
  prewarmSyncHook = onPrewarmSync || null;
}

export function isPrewarmActive(pw) {
  if (!pw) return false;
  return pw.state === "running" || (pw.state === "paused_quota" && !pw.finished_at);
}

export function renderPrewarmBlock(pw, badgeNode, bodyNode) {
  const st = pw.state || "idle";
  badgeNode.textContent = st;
  badgeNode.className = `badge ${
    st === "running" ? "badge-accent" :
    st === "completed" ? "badge-ok" :
    st === "paused_quota" ? "badge-warn" :
    st === "failed" ? "badge-danger" : "badge-muted"
  }`;

  if (st === "idle" && !pw.job_id) {
    bodyNode.replaceChildren(el("div", "muted", "No background trickle pre-warm job has run since server startup."));
    return;
  }

  const total = pw.total || 0;
  const processed = pw.processed || 0;
  const pct = total > 0 ? Math.min(100, Math.round((processed / total) * 100)) : 0;
  const tone = st === "paused_quota" ? "warn" : st === "failed" ? "danger" : "";

  const statsRow = el("div", "prewarm-stats",
    ...[
      `Provider: ${pw.provider || "—"}`,
      `Mode: ${pw.mode || "—"}`,
      `Progress: ${fmtInt(processed)} / ${fmtInt(total)} (${pct}%)`,
      `Hits: ${fmtInt(pw.hits || 0)}`,
      `Fetched: ${fmtInt(pw.fetched || 0)}`,
      `Media: ${fmtInt(pw.media_fetched || 0)}`,
      `Skipped: ${fmtInt(pw.skipped || 0)}`,
      `Errors: ${fmtInt(pw.errors || 0)}`,
    ].map((p) => el("span", "", p)),
  );

  const nodes = [renderProgressBar(pct, tone), statsRow];
  if (pw.paused_until) {
    nodes.push(el("div", "muted", `Paused until: ${fmtUnix(pw.paused_until)}`));
  }
  if (pw.last_error) {
    nodes.push(el("div", "alert alert-error", `Last error: ${pw.last_error}`));
  }
  bodyNode.replaceChildren(...nodes);
}

export async function loadHealthAndStats() {
  if (state.overviewAbort) state.overviewAbort.abort();
  const ctrl = new AbortController();
  state.overviewAbort = ctrl;

  const healthPill = $("health-pill");
  const errBox = $("overview-error");
  const checkedAt = new Date().toLocaleTimeString();

  const healthPromise = apiFetch("/v1/health", { signal: ctrl.signal })
    .then(({ resp, data }) => ({ ok: true, resp, data }))
    .catch((err) => ({ ok: false, err }));
  const statsPromise = apiFetch("/v1/stats", { signal: ctrl.signal })
    .then(({ resp, data }) => ({ ok: true, resp, data }))
    .catch((err) => ({ ok: false, err }));

  const [healthRes, statsRes] = await Promise.all([healthPromise, statsPromise]);
  if (state.overviewAbort === ctrl) state.overviewAbort = null;
  if (ctrl.signal.aborted) return;

  if (!healthRes.ok) {
    if (healthRes.err.name !== "AbortError") {
      healthPill.className = "pill pill-btn pill-danger";
      healthPill.textContent = "Server Offline";
      healthPill.title = `Unable to reach RetroCache (/v1/health) — checked ${checkedAt}. Click to re-check.`;
    }
  } else if (healthRes.resp.ok && healthRes.data && healthRes.data.status === "ok") {
    healthPill.className = "pill pill-btn pill-ok";
    healthPill.textContent = "API & DB: OK";
    healthPill.title = `HTTP server and SQLite database health check (/v1/health): OK — checked ${checkedAt}. Click to re-check.`;
  } else {
    healthPill.className = "pill pill-btn pill-danger";
    healthPill.textContent = "DB Degraded";
    healthPill.title = `GET /v1/health reported a SQLite database error (HTTP ${healthRes.resp.status}) — checked ${checkedAt}. Click to re-check.`;
  }

  if (!statsRes.ok) {
    if (statsRes.err.name !== "AbortError") {
      showAlert(errBox, `Failed to load /v1/stats: ${statsRes.err.message}`, "error");
    }
    return;
  }
  if (!statsRes.resp.ok || !statsRes.data) {
    showAlert(errBox, `Failed to load /v1/stats (HTTP ${statsRes.resp.status})`, "error");
    return;
  }
  showAlert(errBox, "", "");
  renderStats(statsRes.data);
}

export function renderStats(stats) {
  const verBadge = $("version-badge");
  if (stats.version) {
    verBadge.textContent = `v${stats.version.replace(/^v/, "")}`;
    verBadge.classList.remove("hidden");
  }

  const st = stats.storage || {};
  const byCat = st.media_bytes_by_category || {};
  const imgBytes = byCat.image || 0;
  const vidBytes = byCat.video || 0;
  const manBytes = byCat.manual || 0;
  const totalMediaBytes = imgBytes + vidBytes + manBytes;

  $("kpi-games").textContent = fmtInt(st.games_count || 0);
  $("kpi-hashes").textContent = fmtInt(st.rom_hashes_count || 0);
  $("kpi-blobs").textContent = fmtInt(st.media_blobs_count || 0);
  $("kpi-media-total").textContent = `${fmtBytes(totalMediaBytes)} on disk`;
  $("kpi-hits").textContent = fmtInt(st.raw_response_hits_total || 0);
  $("kpi-raw-rows").textContent = `${fmtInt(st.raw_responses_count || 0)} cached responses`;

  // Media breakdown
  renderKvList([
    ["Images", fmtBytes(imgBytes)],
    ["Videos", fmtBytes(vidBytes)],
    ["Manuals", fmtBytes(manBytes)],
    ["Total MediaCAS", fmtBytes(totalMediaBytes)],
  ], $("media-breakdown"));

  // ScreenScraper Quota
  const q = stats.quota || {};
  const breakerBadge = $("quota-breaker-badge");
  breakerBadge.className = `badge ${q.breaker_open ? "badge-danger" : "badge-ok"}`;
  breakerBadge.textContent = q.breaker_open ? "Breaker Open" : "Active";

  const reqToday = q.requests_today || 0;
  const maxDay = q.max_requests_per_day || 0;
  const pct = maxDay > 0 ? Math.min(100, Math.round((reqToday / maxDay) * 100)) : 0;
  const qRows = [
    ["Requests Today", maxDay > 0 ? `${fmtInt(reqToday)} / ${fmtInt(maxDay)} (${pct}%)` : `${fmtInt(reqToday)} (limit pending first call)`],
    ["Upstream Max Threads", fmtInt(q.max_threads || 0)],
  ];
  if (q.breaker_open) {
    qRows.push(["Breaker Reason", q.breaker_reason || "quota exceeded"]);
    if (q.retry_after_seconds) qRows.push(["Retry After", `${fmtInt(q.retry_after_seconds)}s`]);
  }
  $("quota-summary").replaceChildren(
    renderProgressBar(pct, pct >= 90 ? "danger" : pct >= 75 ? "warn" : ""),
    renderKvList(qRows),
  );

  // Providers
  const providers = stats.providers || {
    screenscraper: { enabled: true, credentials_configured: false, quota: q },
  };
  const order = ["screenscraper", "hasheous", "igdb", "steamgriddb"];
  const keys = [...order.filter((k) => providers[k]), ...Object.keys(providers).filter((k) => !order.includes(k))];
  $("providers-list").replaceChildren(...keys.map((name) => {
    const p = providers[name];
    let sub = "Not configured";
    if (name === "hasheous") sub = p.enabled ? "Keyless (active)" : "Disabled";
    else if (p.credentials_configured) sub = "Credentials configured";
    else if (p.enabled) sub = "Enabled (no server creds)";

    return el("div", "provider-item",
      el("div", "provider-top",
        el("span", "provider-name", formatSourceLabel(name)),
        el("span", `badge ${p.enabled ? "badge-ok" : "badge-muted"}`, p.enabled ? "Enabled" : "Disabled"),
      ),
      el("div", "muted", sub),
    );
  }));

  updatePrewarmProviderOptions(providers);
  renderCatalogSources(st);

  // MITM
  const mitm = stats.mitm || { enabled: false };
  const mitmBadge = $("mitm-status-badge");
  const mitmBody = $("mitm-body");
  const mitmActions = $("mitm-actions");
  if (mitm.enabled) {
    mitmBadge.className = "badge badge-ok";
    mitmBadge.textContent = "Enabled";
    mitmActions.classList.remove("hidden");
    renderKvList([
      ["Mode 1 (CONNECT)", mitm.connect_listen_addr || "disabled"],
      ["Mode 2 (DNS-TLS)", mitm.dns_tls_listen_addr || "disabled"],
      ["Passthrough", mitm.allow_passthrough ? "enabled (port 443 SSRF-guarded)" : "disabled (403 default)"],
      ["CA SHA-256", mitm.ca_fingerprint_sha256 || "—", "kv-val-hash"],
      ["Intercept Domains", (mitm.intercept_domains || []).join(", ") || "—"],
    ], mitmBody);
  } else {
    mitmBadge.className = "badge badge-muted";
    mitmBadge.textContent = "Disabled";
    mitmActions.classList.add("hidden");
    mitmBody.replaceChildren(el("div", "muted", "Transparent HTTPS MITM proxy is disabled (mitm.enabled: false). Enable it in config or RETROCACHE_MITM_ENABLED=true to serve /v1/ca.crt."));
  }

  // Prewarm Overview (+ Admin sync when unlocked)
  const pw = stats.prewarm || { state: "idle" };
  renderPrewarmBlock(pw, $("prewarm-state-badge"), $("prewarm-overview-body"));
  if (state.adminUnlocked && prewarmSyncHook) {
    prewarmSyncHook(pw);
  }
}

function updatePrewarmProviderOptions(providers) {
  const sel = $("pw-provider");
  if (!sel || !providers) return;
  const labels = {
    hasheous: "Hasheous (keyless)",
    screenscraper: "ScreenScraper",
    igdb: "IGDB v4",
  };
  for (const opt of sel.options) {
    const p = providers[opt.value];
    const base = labels[opt.value] || opt.value;
    if (p && !p.enabled) opt.textContent = `${base} (disabled)`;
    else if (opt.value !== "hasheous" && p && !p.credentials_configured) opt.textContent = `${base} (no credentials)`;
    else opt.textContent = base;
  }
}

function renderCatalogSources(st) {
  const grid = $("catalog-sources-list");
  const badge = $("catalog-sources-badge");
  if (!grid) return;

  const gMap = (st && st.games_by_source && typeof st.games_by_source === "object") ? st.games_by_source : {};
  const hMap = (st && st.rom_hashes_by_source && typeof st.rom_hashes_by_source === "object") ? st.rom_hashes_by_source : {};
  const mMap = (st && st.media_assets_by_source && typeof st.media_assets_by_source === "object") ? st.media_assets_by_source : {};
  const readCount = (obj, k) => (hasOwn.call(obj, k) ? (Number(obj[k]) || 0) : 0);

  const builtinPrewarm = ["launchbox", "libretro", "esde"];
  const extraSet = new Set();
  for (const m of [gMap, hMap, mMap]) {
    for (const k of Object.keys(m)) {
      if (!builtinPrewarm.includes(k)) extraSet.add(k);
    }
  }
  const extraKeys = Array.from(extraSet)
    .filter((k) => readCount(gMap, k) + readCount(hMap, k) + readCount(mMap, k) > 0)
    .sort();

  let activeCount = 0;
  const nodes = [...builtinPrewarm, ...extraKeys].map((key) => {
    const games = readCount(gMap, key);
    const hashes = readCount(hMap, key);
    const media = readCount(mMap, key);
    const populated = (games + hashes + media) > 0;
    if (populated) activeCount += 1;

    const metrics = `${fmtInt(games)} ${games === 1 ? "primary game" : "primary games"} · ${fmtInt(hashes)} ${hashes === 1 ? "ROM hash" : "ROM hashes"} · ${fmtInt(media)} media`;
    return el("div", "provider-item",
      el("div", "provider-top",
        el("span", "source-name", formatSourceLabel(key)),
        el("span", `badge ${populated ? "badge-ok" : "badge-muted"}`, populated ? "Populated" : "Not imported"),
      ),
      el("div", "source-metrics", metrics),
    );
  });

  grid.replaceChildren(...nodes);
  if (badge) {
    badge.className = `badge ${activeCount > 0 ? "badge-ok" : "badge-muted"}`;
    badge.textContent = `${fmtInt(activeCount)} active`;
  }
}
