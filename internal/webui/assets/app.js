"use strict";

(function () {
  const SESSION_KEY = "retrocache_admin_api_key";
  const VS_ROW_HEIGHT = 44;
  const VS_MAX_SCROLL_HEIGHT = 5000000;
  const VS_CHUNK_SIZE = 200;
  const VS_OVERSCAN = 8;
  const VS_PREFETCH_RADIUS = 2;
  const VS_MAX_CACHED_CHUNKS = 60;
  const VS_SCROLL_DEBOUNCE_MS = 90;

  const ALPHA_LETTERS = [
    "#", "A", "B", "C", "D", "E", "F", "G", "H", "I", "J", "K", "L", "M",
    "N", "O", "P", "Q", "R", "S", "T", "U", "V", "W", "X", "Y", "Z",
  ];

  const SOURCE_LABELS = {
    launchbox: "LaunchBox",
    libretro: "Libretro / No-Intro DATs",
    esde: "ES-DE / Skyscraper",
    screenscraper: "ScreenScraper",
    igdb: "IGDB",
    steamgriddb: "SteamGridDB",
    hasheous: "Hasheous",
  };

  const SOURCE_SHORT_LABELS = {
    launchbox: "LaunchBox",
    libretro: "Libretro",
    esde: "ES-DE",
    screenscraper: "ScreenScraper",
    igdb: "IGDB",
    steamgriddb: "SteamGridDB",
    hasheous: "Hasheous",
  };

  const RELEASE_TYPE_META = {
    official: ["Official", "badge-ok"],
    rom_hack: ["ROM Hack", "badge-warn"],
    homebrew: ["Homebrew", "badge-accent"],
    unlicensed: ["Unlicensed", "badge-danger"],
    prototype: ["Prototype", "badge-warn"],
    demo: ["Demo", "badge-muted"],
    bios: ["BIOS", "badge-muted"],
  };

  const hasOwn = Object.prototype.hasOwnProperty;

  const state = {
    activeTab: "overview",
    systems: [],
    systemsAlpha: [],
    systemBySlug: new Map(),
    lastStats: null,
    catalogQuery: "",
    catalogSystem: "",
    catalogReleaseType: "",
    catalogHideUnofficial: true,
    catalogGen: 0,
    catalogTotal: 0,
    catalogInitialized: false,
    catalogChunks: new Map(),
    catalogCacheVersion: 0,
    catalogInFlight: new Map(),
    catalogFailedChunks: new Set(),
    catalogJumpAbort: null,
    catalogSearchDebounce: null,
    catalogScrollDebounce: null,
    catalogScrollRAF: 0,
    lastRenderedRange: null,
    lastCatalogScrollTop: 0,
    wheelRemainder: 0,
    lastActiveLetter: "",
    comboOpen: false,
    comboFiltering: false,
    comboActiveIndex: -1,
    comboItems: [],
    adminKey: sessionStorage.getItem(SESSION_KEY) || "",
    adminUnlocked: false,
    lastFocusedEl: null,
    lastFocusedGameId: null,
    overviewTimer: null,
    prewarmTimer: null,
  };

  function $(id) {
    return document.getElementById(id);
  }

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function clear(node) {
    while (node.firstChild) node.removeChild(node.firstChild);
  }

  function fmtInt(n) {
    if (typeof n !== "number" || !Number.isFinite(n)) return "0";
    return n.toLocaleString();
  }

  function fmtBytes(bytes) {
    if (!bytes || bytes <= 0) return "0 B";
    const units = ["B", "KiB", "MiB", "GiB", "TiB"];
    let val = bytes;
    let idx = 0;
    while (val >= 1024 && idx < units.length - 1) {
      val /= 1024;
      idx++;
    }
    return `${val.toFixed(idx === 0 ? 0 : 1)} ${units[idx]}`;
  }

  function fmtUnix(ts) {
    if (!ts) return "—";
    return new Date(ts * 1000).toLocaleString();
  }

  function showAlert(node, msg, kind) {
    if (!msg) {
      node.classList.add("hidden");
      node.textContent = "";
      return;
    }
    node.className = `alert ${kind === "ok" ? "alert-ok" : "alert-error"}`;
    node.textContent = msg;
  }

  function safeCacheOnlyMediaURL(rawUrl) {
    if (typeof rawUrl !== "string" || !rawUrl.startsWith("/v1/")) {
      return null;
    }
    const u = new URL(rawUrl, window.location.origin);
    u.searchParams.set("fetch", "false");
    return u.pathname + u.search;
  }

  async function apiFetch(path, opts) {
    const resp = await fetch(path, opts);
    const ct = resp.headers.get("content-type") || "";
    let data = null;
    if (ct.includes("application/json")) {
      data = await resp.json().catch(() => null);
    }
    return { resp, data };
  }

  function formatSourceLabel(raw) {
    if (!raw) return "—";
    const key = String(raw).trim().toLowerCase();
    return hasOwn.call(SOURCE_LABELS, key) ? SOURCE_LABELS[key] : String(raw);
  }

  function formatSourceShortLabel(raw) {
    if (!raw) return "—";
    const key = String(raw).trim().toLowerCase();
    return hasOwn.call(SOURCE_SHORT_LABELS, key) ? SOURCE_SHORT_LABELS[key] : String(raw);
  }

  function formatReleaseType(raw) {
    if (!raw) return "Unclassified";
    const key = String(raw).trim().toLowerCase();
    return hasOwn.call(RELEASE_TYPE_META, key) ? RELEASE_TYPE_META[key][0] : String(raw);
  }

  function formatSystemName(slug) {
    if (!slug) return "—";
    const key = String(slug).trim().toLowerCase();
    const sys = state.systemBySlug.get(key);
    if (!sys || !sys.display_name || sys.display_name.toLowerCase() === key) {
      return String(slug);
    }
    return `${sys.display_name} (${sys.slug})`;
  }

  function releaseTypeBadge(rt) {
    if (!rt) return null;
    const key = String(rt).trim().toLowerCase();
    const [label, cls] = hasOwn.call(RELEASE_TYPE_META, key)
      ? RELEASE_TYPE_META[key]
      : [String(rt), "badge-muted"];
    return el("span", `badge ${cls}`, label);
  }

  function syncCatalogFilterControls() {
    $("catalog-search").value = state.catalogQuery;
    const sysInput = $("catalog-system-input");
    const sysClear = $("catalog-system-clear");
    if (sysInput && !state.comboFiltering) {
      sysInput.value = state.catalogSystem ? formatSystemName(state.catalogSystem) : "";
    }
    if (sysClear) {
      sysClear.classList.toggle("hidden", state.catalogSystem === "");
    }
    $("catalog-release-type").value = state.catalogReleaseType;
    const hideBox = $("catalog-hide-unofficial");
    hideBox.checked = state.catalogHideUnofficial;
    hideBox.disabled = state.catalogReleaseType !== "";
  }

  // --- Tabs ---
  function switchTab(tabName) {
    if (state.activeTab === "catalog" && tabName !== "catalog") {
      const vp = $("catalog-viewport");
      if (vp) state.lastCatalogScrollTop = vp.scrollTop;
    }
    state.activeTab = tabName;
    document.querySelectorAll(".tab").forEach((btn) => {
      const isCurrent = btn.dataset.tab === tabName;
      btn.classList.toggle("active", isCurrent);
      btn.setAttribute("aria-selected", isCurrent ? "true" : "false");
    });
    document.querySelectorAll(".tab-panel").forEach((panel) => {
      panel.classList.toggle("hidden", panel.id !== `tab-${tabName}`);
    });
    if (tabName === "catalog") {
      syncHeaderScrollbarGutter();
      if (!state.catalogInitialized && state.catalogInFlight.size === 0) {
        resetCatalog();
      } else {
        const vp = $("catalog-viewport");
        if (vp) vp.scrollTop = state.lastCatalogScrollTop;
        renderVirtualWindow();
        ensureVisibleChunksLoaded(true);
      }
    } else if (tabName === "systems") {
      renderSystemsTable();
    } else if (tabName === "overview") {
      loadHealthAndStats();
    } else if (tabName === "admin" && state.adminUnlocked) {
      loadAdminPrewarmStatus();
    }
  }

  // --- Overview ---
  async function loadHealthAndStats() {
    const healthPill = $("health-pill");
    const checkedAt = new Date().toLocaleTimeString();
    try {
      const { resp, data } = await apiFetch("/v1/health");
      if (resp.ok && data && data.status === "ok") {
        healthPill.className = "pill pill-btn pill-ok";
        healthPill.textContent = "API & DB: OK";
        healthPill.title = `HTTP server and SQLite database health check (/v1/health): OK — checked ${checkedAt}. Click to re-check.`;
      } else {
        healthPill.className = "pill pill-btn pill-danger";
        healthPill.textContent = "DB Degraded";
        healthPill.title = `GET /v1/health reported a SQLite database error (HTTP ${resp.status}) — checked ${checkedAt}. Click to re-check.`;
      }
    } catch (_) {
      healthPill.className = "pill pill-btn pill-danger";
      healthPill.textContent = "Server Offline";
      healthPill.title = `Unable to reach RetroCache (/v1/health) — checked ${checkedAt}. Click to re-check.`;
    }

    const errBox = $("overview-error");
    try {
      const { resp, data } = await apiFetch("/v1/stats");
      if (!resp.ok || !data) {
        showAlert(errBox, `Failed to load /v1/stats (HTTP ${resp.status})`, "error");
        return;
      }
      showAlert(errBox, "", "");
      state.lastStats = data;
      renderStats(data);
    } catch (e) {
      showAlert(errBox, `Failed to load /v1/stats: ${e.message}`, "error");
    }
  }

  function renderStats(stats) {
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
    const bd = $("media-breakdown");
    clear(bd);
    [
      ["Images", imgBytes],
      ["Videos", vidBytes],
      ["Manuals", manBytes],
      ["Total MediaCAS", totalMediaBytes],
    ].forEach(([label, val]) => {
      const row = el("div", "kv-row");
      row.appendChild(el("span", "kv-key", label));
      row.appendChild(el("span", "kv-val", fmtBytes(val)));
      bd.appendChild(row);
    });

    // ScreenScraper Quota
    const q = stats.quota || {};
    const breakerBadge = $("quota-breaker-badge");
    if (q.breaker_open) {
      breakerBadge.className = "badge badge-danger";
      breakerBadge.textContent = "Breaker Open";
    } else {
      breakerBadge.className = "badge badge-ok";
      breakerBadge.textContent = "Active";
    }
    const qBox = $("quota-summary");
    clear(qBox);
    const reqToday = q.requests_today || 0;
    const maxDay = q.max_requests_per_day || 0;
    const pct = maxDay > 0 ? Math.min(100, Math.round((reqToday / maxDay) * 100)) : 0;

    const bar = el("div", "progress-track");
    const fill = el("div", `progress-fill ${pct >= 90 ? "danger" : pct >= 75 ? "warn" : ""}`);
    fill.style.width = `${pct}%`;
    bar.appendChild(fill);
    qBox.appendChild(bar);

    const qRows = [
      ["Requests Today", maxDay > 0 ? `${fmtInt(reqToday)} / ${fmtInt(maxDay)} (${pct}%)` : `${fmtInt(reqToday)} (limit pending first call)`],
      ["Upstream Max Threads", fmtInt(q.max_threads || 0)],
    ];
    if (q.breaker_open) {
      qRows.push(["Breaker Reason", q.breaker_reason || "quota exceeded"]);
      if (q.retry_after_seconds) {
        qRows.push(["Retry After", `${fmtInt(q.retry_after_seconds)}s`]);
      }
    }
    const qList = el("div", "kv-list");
    qRows.forEach(([k, v]) => {
      const row = el("div", "kv-row");
      row.appendChild(el("span", "kv-key", k));
      row.appendChild(el("span", "kv-val", v));
      qList.appendChild(row);
    });
    qBox.appendChild(qList);

    // Providers
    const pGrid = $("providers-list");
    clear(pGrid);
    const providers = stats.providers || {
      screenscraper: { enabled: true, credentials_configured: false, quota: q },
    };
    const order = ["screenscraper", "hasheous", "igdb", "steamgriddb"];
    const keys = [...order.filter((k) => providers[k]), ...Object.keys(providers).filter((k) => !order.includes(k))];
    keys.forEach((name) => {
      const p = providers[name];
      const item = el("div", "provider-item");
      const top = el("div", "provider-top");
      top.appendChild(el("span", "provider-name", formatSourceLabel(name)));
      const badge = el("span", `badge ${p.enabled ? "badge-ok" : "badge-muted"}`, p.enabled ? "Enabled" : "Disabled");
      top.appendChild(badge);
      item.appendChild(top);

      let sub = "Not configured";
      if (name === "hasheous") {
        sub = p.enabled ? "Keyless (active)" : "Disabled";
      } else if (p.credentials_configured) {
        sub = "Credentials configured";
      } else if (p.enabled) {
        sub = "Enabled (no server creds)";
      }
      item.appendChild(el("div", "muted", sub));
      pGrid.appendChild(item);
    });

    // Update Admin prewarm provider dropdown labels based on readiness
    updatePrewarmProviderOptions(providers);

    // Catalog & Pre-Warm Sources
    renderCatalogSources(st);

    // MITM
    const mitm = stats.mitm || { enabled: false };
    const mitmBadge = $("mitm-status-badge");
    const mitmBody = $("mitm-body");
    const mitmActions = $("mitm-actions");
    clear(mitmBody);
    if (mitm.enabled) {
      mitmBadge.className = "badge badge-ok";
      mitmBadge.textContent = "Enabled";
      mitmActions.classList.remove("hidden");
      const mRows = [
        ["Mode 1 (CONNECT)", mitm.connect_listen_addr || "disabled"],
        ["Mode 2 (DNS-TLS)", mitm.dns_tls_listen_addr || "disabled"],
        ["Passthrough", mitm.allow_passthrough ? "enabled (port 443 SSRF-guarded)" : "disabled (403 default)"],
        ["CA SHA-256", mitm.ca_fingerprint_sha256 || "—"],
        ["Intercept Domains", (mitm.intercept_domains || []).join(", ") || "—"],
      ];
      mRows.forEach(([k, v]) => {
        const row = el("div", "kv-row");
        row.appendChild(el("span", "kv-key", k));
        const valCls = k === "CA SHA-256" ? "kv-val kv-val-hash" : "kv-val";
        row.appendChild(el("span", valCls, v));
        mitmBody.appendChild(row);
      });
    } else {
      mitmBadge.className = "badge badge-muted";
      mitmBadge.textContent = "Disabled";
      mitmActions.classList.add("hidden");
      mitmBody.appendChild(el("div", "muted", "Transparent HTTPS MITM proxy is disabled (mitm.enabled: false). Enable it in config or RETROCACHE_MITM_ENABLED=true to serve /v1/ca.crt."));
    }

    // Prewarm Overview
    renderPrewarmBlock(stats.prewarm || { state: "idle" }, $("prewarm-state-badge"), $("prewarm-overview-body"));
    if (state.adminUnlocked) {
      renderPrewarmBlock(stats.prewarm || { state: "idle" }, $("admin-prewarm-badge"), $("admin-prewarm-status"));
      syncPrewarmButtons(stats.prewarm);
    }
  }

  function isPrewarmActive(pw) {
    if (!pw) return false;
    return pw.state === "running" || (pw.state === "paused_quota" && !pw.finished_at);
  }

  function renderPrewarmBlock(pw, badgeNode, bodyNode) {
    const st = pw.state || "idle";
    badgeNode.textContent = st;
    badgeNode.className = `badge ${
      st === "running" ? "badge-accent" :
      st === "completed" ? "badge-ok" :
      st === "paused_quota" ? "badge-warn" :
      st === "failed" ? "badge-danger" : "badge-muted"
    }`;
    clear(bodyNode);
    if (st === "idle" && !pw.job_id) {
      bodyNode.appendChild(el("div", "muted", "No background trickle pre-warm job has run since server startup."));
      return;
    }

    const total = pw.total || 0;
    const processed = pw.processed || 0;
    const pct = total > 0 ? Math.min(100, Math.round((processed / total) * 100)) : 0;
    const bar = el("div", "progress-track");
    const fill = el("div", `progress-fill ${st === "paused_quota" ? "warn" : st === "failed" ? "danger" : ""}`);
    fill.style.width = `${pct}%`;
    bar.appendChild(fill);
    bodyNode.appendChild(bar);

    const row = el("div", "prewarm-stats");
    const parts = [
      `Provider: ${pw.provider || "—"}`,
      `Mode: ${pw.mode || "—"}`,
      `Progress: ${fmtInt(processed)} / ${fmtInt(total)} (${pct}%)`,
      `Hits: ${fmtInt(pw.hits || 0)}`,
      `Fetched: ${fmtInt(pw.fetched || 0)}`,
      `Media: ${fmtInt(pw.media_fetched || 0)}`,
      `Skipped: ${fmtInt(pw.skipped || 0)}`,
      `Errors: ${fmtInt(pw.errors || 0)}`,
    ];
    parts.forEach((p) => row.appendChild(el("span", "", p)));
    bodyNode.appendChild(row);

    if (pw.paused_until) {
      bodyNode.appendChild(el("div", "muted", `Paused until: ${fmtUnix(pw.paused_until)}`));
    }
    if (pw.last_error) {
      bodyNode.appendChild(el("div", "alert alert-error", `Last error: ${pw.last_error}`));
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
    Array.from(sel.options).forEach((opt) => {
      const p = providers[opt.value];
      const base = labels[opt.value] || opt.value;
      if (p && !p.enabled) {
        opt.textContent = `${base} (disabled)`;
      } else if (opt.value !== "hasheous" && p && !p.credentials_configured) {
        opt.textContent = `${base} (no credentials)`;
      } else {
        opt.textContent = base;
      }
    });
  }

  function renderCatalogSources(st) {
    const grid = $("catalog-sources-list");
    const badge = $("catalog-sources-badge");
    if (!grid) return;
    clear(grid);

    const gMap = (st && st.games_by_source && typeof st.games_by_source === "object") ? st.games_by_source : {};
    const hMap = (st && st.rom_hashes_by_source && typeof st.rom_hashes_by_source === "object") ? st.rom_hashes_by_source : {};
    const mMap = (st && st.media_assets_by_source && typeof st.media_assets_by_source === "object") ? st.media_assets_by_source : {};

    const readCount = (obj, k) => (hasOwn.call(obj, k) ? (Number(obj[k]) || 0) : 0);

    const builtinPrewarm = ["launchbox", "libretro", "esde"];
    const extraSet = new Set();
    [gMap, hMap, mMap].forEach((m) => {
      Object.keys(m).forEach((k) => {
        if (!builtinPrewarm.includes(k)) extraSet.add(k);
      });
    });

    const extraKeys = Array.from(extraSet)
      .filter((k) => readCount(gMap, k) + readCount(hMap, k) + readCount(mMap, k) > 0)
      .sort();

    const orderedKeys = [...builtinPrewarm, ...extraKeys];
    let activeCount = 0;

    orderedKeys.forEach((key) => {
      const games = readCount(gMap, key);
      const hashes = readCount(hMap, key);
      const media = readCount(mMap, key);
      const populated = (games + hashes + media) > 0;
      if (populated) activeCount += 1;

      const item = el("div", "provider-item");
      const top = el("div", "provider-top");
      top.appendChild(el("span", "source-name", formatSourceLabel(key)));
      top.appendChild(el("span", `badge ${populated ? "badge-ok" : "badge-muted"}`, populated ? "Populated" : "Not imported"));
      item.appendChild(top);

      const gameLabel = games === 1 ? "primary game" : "primary games";
      const hashLabel = hashes === 1 ? "ROM hash" : "ROM hashes";
      const metrics = `${fmtInt(games)} ${gameLabel} · ${fmtInt(hashes)} ${hashLabel} · ${fmtInt(media)} media`;
      item.appendChild(el("div", "source-metrics", metrics));
      grid.appendChild(item);
    });

    if (badge) {
      badge.className = `badge ${activeCount > 0 ? "badge-ok" : "badge-muted"}`;
      badge.textContent = `${fmtInt(activeCount)} active`;
    }
  }

  // --- Systems ---
  async function loadSystems() {
    try {
      const { resp, data } = await apiFetch("/v1/systems");
      if (!resp.ok || !data || !Array.isArray(data.systems)) return;
      state.systems = data.systems.slice().sort((a, b) => (b.game_count - a.game_count) || a.display_name.localeCompare(b.display_name));
      state.systemsAlpha = data.systems.slice().sort((a, b) => a.display_name.localeCompare(b.display_name) || a.slug.localeCompare(b.slug));
      state.systemBySlug = new Map();
      data.systems.forEach((sys) => {
        if (sys && sys.slug) state.systemBySlug.set(String(sys.slug).toLowerCase(), sys);
      });
      populateSystemSelect($("pw-system"), false);
      syncCatalogFilterControls();
      if (state.comboOpen) renderSystemComboboxList();
      renderSystemsTable();
    } catch (_) {
      // ignore transient error
    }
  }

  function populateSystemSelect(selectEl, includeCount) {
    if (!selectEl) return;
    const prev = selectEl.value;
    clear(selectEl);
    selectEl.appendChild(el("option", "", "All Systems"));
    selectEl.firstChild.value = "";
    state.systemsAlpha.forEach((sys) => {
      const opt = document.createElement("option");
      opt.value = sys.slug;
      opt.textContent = includeCount
        ? `${sys.display_name} (${fmtInt(sys.game_count)})`
        : `${sys.display_name} (${sys.slug})`;
      selectEl.appendChild(opt);
    });
    selectEl.value = prev;
  }

  // --- Searchable Alphabetical Systems Combobox ---
  function openSystemCombobox(filtering) {
    const input = $("catalog-system-input");
    const list = $("catalog-system-listbox");
    if (!input || !list) return;
    state.comboOpen = true;
    state.comboFiltering = !!filtering;
    input.setAttribute("aria-expanded", "true");
    list.classList.remove("hidden");
    renderSystemComboboxList();
  }

  function closeSystemCombobox(revertInput) {
    const input = $("catalog-system-input");
    const list = $("catalog-system-listbox");
    state.comboOpen = false;
    state.comboFiltering = false;
    state.comboActiveIndex = -1;
    if (input) {
      input.setAttribute("aria-expanded", "false");
      input.removeAttribute("aria-activedescendant");
      if (revertInput) {
        input.value = state.catalogSystem ? formatSystemName(state.catalogSystem) : "";
      }
    }
    if (list) list.classList.add("hidden");
  }

  function selectSystemOption(slug) {
    const changed = state.catalogSystem !== slug;
    state.catalogSystem = slug;
    closeSystemCombobox(true);
    syncCatalogFilterControls();
    if (changed) {
      resetCatalog();
    }
  }

  function renderSystemComboboxList() {
    const input = $("catalog-system-input");
    const list = $("catalog-system-listbox");
    if (!input || !list) return;

    const q = state.comboFiltering ? (input.value || "").trim().toLowerCase() : "";
    const items = [];
    if (!q || "all systems".includes(q)) {
      items.push({ slug: "", display_name: "All Systems", game_count: null });
    }
    state.systemsAlpha.forEach((sys) => {
      if (!q || sys.display_name.toLowerCase().includes(q) || sys.slug.toLowerCase().includes(q)) {
        items.push(sys);
      }
    });
    state.comboItems = items;

    clear(list);
    if (items.length === 0) {
      state.comboActiveIndex = -1;
      input.removeAttribute("aria-activedescendant");
      list.appendChild(el("li", "combobox-empty", "No matching systems"));
      return;
    }

    if (state.comboActiveIndex < 0 || state.comboActiveIndex >= items.length) {
      const selectedIdx = items.findIndex((it) => it.slug === state.catalogSystem);
      state.comboActiveIndex = selectedIdx >= 0 ? selectedIdx : 0;
    }

    items.forEach((item, idx) => {
      const li = document.createElement("li");
      li.id = `sys-opt-${idx}`;
      li.setAttribute("role", "option");
      const isSelected = item.slug === state.catalogSystem;
      const isActive = idx === state.comboActiveIndex;
      li.setAttribute("aria-selected", isSelected ? "true" : "false");
      li.className = `combobox-option${isActive ? " active" : ""}`;

      li.appendChild(el("span", "combobox-option-name", item.display_name));
      if (item.slug) {
        const countStr = item.game_count != null ? ` · ${fmtInt(item.game_count)}` : "";
        li.appendChild(el("span", "combobox-option-meta", `${item.slug}${countStr}`));
      }

      li.addEventListener("mousedown", (ev) => {
        ev.preventDefault();
        selectSystemOption(item.slug);
      });
      li.addEventListener("mouseenter", () => {
        setComboActiveIndex(idx, false);
      });
      list.appendChild(li);
    });

    setComboActiveIndex(state.comboActiveIndex, false);
  }

  function setComboActiveIndex(idx, scrollIntoView) {
    const input = $("catalog-system-input");
    const list = $("catalog-system-listbox");
    if (!list || state.comboItems.length === 0) return;
    const bounded = Math.max(0, Math.min(state.comboItems.length - 1, idx));
    state.comboActiveIndex = bounded;
    const children = list.children;
    for (let i = 0; i < children.length; i++) {
      children[i].classList.toggle("active", i === bounded);
    }
    const activeEl = children[bounded];
    if (activeEl && input) {
      input.setAttribute("aria-activedescendant", activeEl.id);
      if (scrollIntoView && typeof activeEl.scrollIntoView === "function") {
        activeEl.scrollIntoView({ block: "nearest" });
      }
    }
  }

  function renderSystemsTable() {
    const tbody = $("systems-tbody");
    clear(tbody);
    const q = ($("systems-filter").value || "").trim().toLowerCase();
    const popOnly = $("systems-populated-only").checked;

    const filtered = state.systems.filter((s) => {
      if (popOnly && !s.game_count) return false;
      if (q && !s.display_name.toLowerCase().includes(q) && !s.slug.toLowerCase().includes(q)) return false;
      return true;
    });

    if (filtered.length === 0) {
      const tr = document.createElement("tr");
      const td = el("td", "muted", "No matching systems.");
      td.colSpan = 6;
      tr.appendChild(td);
      tbody.appendChild(tr);
      return;
    }

    filtered.forEach((sys) => {
      const tr = document.createElement("tr");
      tr.appendChild(el("td", "", sys.display_name));
      const slugTd = document.createElement("td");
      slugTd.appendChild(el("code", "", sys.slug));
      tr.appendChild(slugTd);
      tr.appendChild(el("td", "num", fmtInt(sys.game_count || 0)));
      tr.appendChild(el("td", "num", sys.screenscraper_id != null ? String(sys.screenscraper_id) : "—"));
      tr.appendChild(el("td", "num", sys.igdb_platform_id != null ? String(sys.igdb_platform_id) : "—"));
      const actTd = document.createElement("td");
      const btn = el("button", "btn btn-ghost", "Browse");
      btn.type = "button";
      btn.addEventListener("click", () => {
        state.catalogQuery = "";
        state.catalogSystem = sys.slug;
        state.catalogReleaseType = "";
        state.catalogHideUnofficial = true;
        syncCatalogFilterControls();
        switchTab("catalog");
        resetCatalog();
      });
      actTd.appendChild(btn);
      tr.appendChild(actTd);
      tbody.appendChild(tr);
    });
  }

  // --- Virtual Scroll Catalog & # A-Z Scroll-Jump ---
  function initAlphaBar() {
    const bar = $("catalog-alpha-bar");
    if (!bar) return;
    clear(bar);
    ALPHA_LETTERS.forEach((letter) => {
      const btn = el("button", "alpha-btn", letter);
      btn.type = "button";
      btn.dataset.letter = letter;
      btn.setAttribute("aria-pressed", "false");
      btn.title = letter === "#" ? "Jump to start (# / digits / symbols)" : `Jump to titles starting with ${letter}`;
      btn.addEventListener("click", () => jumpToLetter(letter));
      bar.appendChild(btn);
    });
  }

  function setActiveLetter(letter) {
    if (state.lastActiveLetter === letter) return;
    state.lastActiveLetter = letter;
    const bar = $("catalog-alpha-bar");
    if (!bar) return;
    const btns = bar.querySelectorAll(".alpha-btn");
    btns.forEach((btn) => {
      const active = letter !== "" && btn.dataset.letter === letter;
      btn.classList.toggle("active", active);
      btn.setAttribute("aria-pressed", active ? "true" : "false");
    });
  }

  function letterForTitle(title) {
    if (!title) return "";
    let s = String(title);
    if (/^the\s+\S/i.test(s)) {
      s = s.replace(/^the\s+/i, "");
    }
    const ch = s.charAt(0);
    if (/^[A-Za-z]/.test(ch)) return ch.toUpperCase();
    const code = ch.charCodeAt(0);
    if (code < 0x61) return "#";
    return "";
  }

  function syncHeaderScrollbarGutter() {
    const vp = $("catalog-viewport");
    const headerWrap = $("catalog-header-wrap");
    if (!vp || !headerWrap) return;
    const gutter = Math.max(0, vp.offsetWidth - vp.clientWidth);
    headerWrap.style.paddingRight = `${gutter}px`;
  }

  function setCatalogError(msg, retryFn) {
    const errBox = $("catalog-error");
    if (!errBox) return;
    clear(errBox);
    if (!msg) {
      errBox.classList.add("hidden");
      return;
    }
    errBox.classList.remove("hidden");
    errBox.appendChild(el("span", "", msg));
    if (typeof retryFn === "function") {
      const retryBtn = el("button", "btn btn-ghost btn-sm", "Retry");
      retryBtn.type = "button";
      retryBtn.addEventListener("click", () => {
        setCatalogError("", null);
        retryFn();
      });
      errBox.appendChild(retryBtn);
    }
  }

  function clearCatalogRequests() {
    window.clearTimeout(state.catalogSearchDebounce);
    state.catalogSearchDebounce = null;
    window.clearTimeout(state.catalogScrollDebounce);
    state.catalogScrollDebounce = null;
    if (state.catalogScrollRAF) {
      window.cancelAnimationFrame(state.catalogScrollRAF);
      state.catalogScrollRAF = 0;
    }
    state.catalogInFlight.forEach((ctrl) => ctrl.abort());
    state.catalogInFlight.clear();
    if (state.catalogJumpAbort) {
      state.catalogJumpAbort.abort();
      state.catalogJumpAbort = null;
    }
  }

  function resetCatalog() {
    clearCatalogRequests();
    state.catalogGen += 1;
    state.catalogTotal = 0;
    state.catalogInitialized = false;
    state.catalogChunks.clear();
    state.catalogCacheVersion += 1;
    state.catalogFailedChunks.clear();
    state.lastRenderedRange = null;
    state.lastCatalogScrollTop = 0;
    state.wheelRemainder = 0;
    setCatalogError("", null);
    setActiveLetter("");

    const isSearch = state.catalogQuery.trim() !== "";
    const alphaBar = $("catalog-alpha-bar");
    if (alphaBar) alphaBar.classList.toggle("hidden", isSearch);

    const vp = $("catalog-viewport");
    if (vp) vp.scrollTop = 0;
    const emptyEl = $("catalog-empty");
    if (emptyEl) emptyEl.classList.add("hidden");

    renderVirtualWindow();
    fetchCatalogChunk(0, state.catalogGen, true);
  }

  function getCachedGame(rowIndex) {
    const chunkIndex = Math.floor(rowIndex / VS_CHUNK_SIZE);
    const chunk = state.catalogChunks.get(chunkIndex);
    if (!chunk) return null;
    const localIdx = rowIndex - chunkIndex * VS_CHUNK_SIZE;
    return localIdx >= 0 && localIdx < chunk.length ? chunk[localIdx] : null;
  }

  function getVisibleChunkBounds() {
    if (!state.catalogInitialized || state.catalogTotal <= 0) {
      return { firstChunk: 0, lastChunk: 0 };
    }
    const m = computeVirtualMetrics(state.catalogTotal);
    return {
      firstChunk: Math.floor(m.firstRow / VS_CHUNK_SIZE),
      lastChunk: Math.floor(Math.max(0, m.visibleEndRow - 1) / VS_CHUNK_SIZE),
    };
  }

  function putCachedChunk(chunkIndex, items) {
    if (state.catalogChunks.has(chunkIndex)) {
      state.catalogChunks.delete(chunkIndex);
    }
    state.catalogChunks.set(chunkIndex, items);

    if (state.catalogChunks.size > VS_MAX_CACHED_CHUNKS) {
      const { firstChunk, lastChunk } = getVisibleChunkBounds();
      for (const key of state.catalogChunks.keys()) {
        if (state.catalogChunks.size <= VS_MAX_CACHED_CHUNKS) break;
        if (key >= firstChunk - VS_PREFETCH_RADIUS && key <= lastChunk + VS_PREFETCH_RADIUS) continue;
        state.catalogChunks.delete(key);
      }
    }
    state.catalogCacheVersion += 1;
  }

  function computeVirtualMetrics(total) {
    const vp = $("catalog-viewport");
    const rawHeight = vp ? vp.clientHeight : 520;
    const viewportHeight = Math.max(VS_ROW_HEIGHT, rawHeight > 0 ? rawHeight : 520);
    const contentHeight = total * VS_ROW_HEIGHT;
    const canvasHeight = Math.min(contentHeight, VS_MAX_SCROLL_HEIGHT);
    const maxScrollTop = Math.max(0, canvasHeight - viewportHeight);
    const rawScrollTop = vp ? vp.scrollTop : 0;
    const clampedScrollTop = Math.max(0, Math.min(rawScrollTop, maxScrollTop));
    const maxLogicalScroll = Math.max(0, contentHeight - viewportHeight);
    const logicalScrollTop = contentHeight <= VS_MAX_SCROLL_HEIGHT
      ? clampedScrollTop
      : (maxScrollTop > 0 ? (clampedScrollTop / maxScrollTop) * maxLogicalScroll : 0);

    const firstRow = total > 0 ? Math.max(0, Math.min(total - 1, Math.floor(logicalScrollTop / VS_ROW_HEIGHT))) : 0;
    const visibleEndRow = total > 0 ? Math.min(total, Math.max(firstRow + 1, Math.ceil((logicalScrollTop + viewportHeight) / VS_ROW_HEIGHT))) : 0;
    const startRow = total > 0 ? Math.max(0, firstRow - VS_OVERSCAN) : 0;
    const endRow = total > 0 ? Math.min(total - 1, visibleEndRow - 1 + VS_OVERSCAN) : -1;
    const offsetY = clampedScrollTop - (logicalScrollTop - startRow * VS_ROW_HEIGHT);

    return {
      total,
      viewportHeight,
      contentHeight,
      canvasHeight,
      maxScrollTop,
      clampedScrollTop,
      maxLogicalScroll,
      logicalScrollTop,
      firstRow,
      visibleEndRow,
      startRow,
      endRow,
      offsetY,
    };
  }

  function buildSkeletonRow() {
    const row = el("div", "vs-row vs-skeleton");
    row.setAttribute("aria-hidden", "true");
    ["vs-skel-lg", "vs-skel-sm", "vs-skel-sm", "vs-skel-md", "vs-skel-sm", "vs-skel-md"].forEach((cls) => {
      const cell = el("div", "vs-cell");
      cell.appendChild(el("span", `vs-skel-bar ${cls}`));
      row.appendChild(cell);
    });
    return row;
  }

  function buildGameRow(g, rowIndex) {
    const row = el("div", "vs-row");
    row.setAttribute("role", "row");
    row.setAttribute("aria-rowindex", String(rowIndex + 2));
    row.dataset.gameId = String(g.id);
    row.tabIndex = 0;

    row.addEventListener("click", () => openGameModal(g.id, row));
    row.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter" || ev.key === " ") {
        ev.preventDefault();
        openGameModal(g.id, row);
      }
    });

    // Title + inline release type pill
    const titleCell = el("div", "vs-cell vs-title-cell");
    titleCell.setAttribute("role", "cell");
    const titleSpan = el("span", "vs-title-text", g.canonical_title);
    titleSpan.title = g.canonical_title;
    titleCell.appendChild(titleSpan);
    const rtBadge = releaseTypeBadge(g.release_type);
    if (rtBadge) titleCell.appendChild(rtBadge);
    row.appendChild(titleCell);

    // System
    const sysCell = el("div", "vs-cell");
    sysCell.setAttribute("role", "cell");
    const sysCode = el("code", "", g.system_slug);
    sysCode.title = formatSystemName(g.system_slug);
    sysCell.appendChild(sysCode);
    row.appendChild(sysCell);

    // Release
    const relCell = el("div", "vs-cell vs-date", g.release_date || "—");
    relCell.setAttribute("role", "cell");
    row.appendChild(relCell);

    // Developer
    const devText = g.developer || "—";
    const devCell = el("div", "vs-cell", devText);
    devCell.setAttribute("role", "cell");
    if (g.developer) devCell.title = g.developer;
    row.appendChild(devCell);

    // Source
    const srcCell = el("div", "vs-cell");
    srcCell.setAttribute("role", "cell");
    const srcBadge = el("span", "badge badge-muted", formatSourceShortLabel(g.source));
    srcBadge.title = formatSourceLabel(g.source);
    srcCell.appendChild(srcBadge);
    row.appendChild(srcCell);

    // Provider IDs
    const idsCell = el("div", "vs-cell vs-ids");
    idsCell.setAttribute("role", "cell");
    if (g.screenscraper_id) idsCell.appendChild(el("span", "badge badge-accent", `SS:${g.screenscraper_id}`));
    if (g.igdb_id) idsCell.appendChild(el("span", "badge badge-ok", `IGDB:${g.igdb_id}`));
    if (g.steamgriddb_id) idsCell.appendChild(el("span", "badge badge-warn", `SGDB:${g.steamgriddb_id}`));
    if (g.launchbox_id) idsCell.appendChild(el("span", "badge badge-muted", `LB:${g.launchbox_id}`));
    if (!idsCell.firstChild) idsCell.appendChild(el("span", "muted", "—"));
    row.appendChild(idsCell);

    return row;
  }

  function renderVirtualWindow() {
    const tableEl = $("catalog-table");
    const vp = $("catalog-viewport");
    const canvas = $("catalog-canvas");
    const win = $("catalog-window");
    const emptyEl = $("catalog-empty");
    const summaryEl = $("catalog-summary");
    const topBtn = $("catalog-top-btn");
    if (!vp || !canvas || !win) return;

    const isSearch = state.catalogQuery.trim() !== "";

    if (!state.catalogInitialized) {
      if (emptyEl) emptyEl.classList.add("hidden");
      if (topBtn) topBtn.classList.add("hidden");
      if (summaryEl) summaryEl.textContent = isSearch ? `Searching "${state.catalogQuery.trim()}"...` : "Loading catalog...";
      if (tableEl) tableEl.setAttribute("aria-rowcount", "1");
      const skelCount = 12;
      canvas.style.height = `${skelCount * VS_ROW_HEIGHT}px`;
      win.style.transform = "translateY(0px)";
      if (!state.lastRenderedRange || state.lastRenderedRange.mode !== "loading") {
        clear(win);
        const frag = document.createDocumentFragment();
        for (let i = 0; i < skelCount; i++) frag.appendChild(buildSkeletonRow());
        win.appendChild(frag);
        state.lastRenderedRange = { mode: "loading", start: 0, end: skelCount - 1, version: state.catalogCacheVersion };
      }
      return;
    }

    const total = state.catalogTotal;
    if (total === 0) {
      canvas.style.height = "0px";
      win.style.transform = "translateY(0px)";
      clear(win);
      state.lastRenderedRange = { mode: "empty", start: 0, end: -1, version: state.catalogCacheVersion };
      if (tableEl) tableEl.setAttribute("aria-rowcount", "1");
      if (emptyEl) {
        emptyEl.textContent = isSearch ? `No games matching "${state.catalogQuery.trim()}".` : "No matching games found.";
        emptyEl.classList.remove("hidden");
      }
      if (summaryEl) summaryEl.textContent = "No matching games";
      if (topBtn) topBtn.classList.add("hidden");
      setActiveLetter("");
      return;
    }

    if (emptyEl) emptyEl.classList.add("hidden");
    const m = computeVirtualMetrics(total);
    if (tableEl) tableEl.setAttribute("aria-rowcount", String(total + 1));
    canvas.style.height = `${m.canvasHeight}px`;
    win.style.transform = `translateY(${m.offsetY}px)`;

    if (topBtn) {
      topBtn.classList.toggle("hidden", m.clampedScrollTop <= VS_ROW_HEIGHT * 2);
    }

    if (summaryEl) {
      const noun = total === 1 ? "game" : "games";
      const prefix = isSearch ? `Search "${state.catalogQuery.trim()}" — ` : "";
      summaryEl.textContent = `${prefix}Viewing ${fmtInt(m.firstRow + 1)}–${fmtInt(m.visibleEndRow)} of ${fmtInt(total)} ${noun}`;
    }

    if (!isSearch) {
      const firstGame = getCachedGame(m.firstRow);
      if (firstGame) {
        setActiveLetter(letterForTitle(firstGame.canonical_title));
      }
    }

    const prev = state.lastRenderedRange;
    if (
      prev &&
      prev.mode === "rows" &&
      prev.start === m.startRow &&
      prev.end === m.endRow &&
      prev.version === state.catalogCacheVersion
    ) {
      return;
    }

    clear(win);
    const frag = document.createDocumentFragment();
    for (let i = m.startRow; i <= m.endRow; i++) {
      const g = getCachedGame(i);
      frag.appendChild(g ? buildGameRow(g, i) : buildSkeletonRow());
    }
    win.appendChild(frag);
    state.lastRenderedRange = { mode: "rows", start: m.startRow, end: m.endRow, version: state.catalogCacheVersion };
  }

  function ensureVisibleChunksLoaded(allowPrefetch) {
    if (!state.catalogInitialized || state.catalogTotal <= 0) return;
    const m = computeVirtualMetrics(state.catalogTotal);
    const firstChunk = Math.floor(m.firstRow / VS_CHUNK_SIZE);
    const lastChunk = Math.floor(Math.max(0, m.visibleEndRow - 1) / VS_CHUNK_SIZE);
    const maxChunk = Math.floor((state.catalogTotal - 1) / VS_CHUNK_SIZE);

    // Abort stale in-flight chunks outside the visible + prefetch window so rapid scrubbing never saturates connections.
    for (const [chunkIdx, ctrl] of state.catalogInFlight.entries()) {
      if (chunkIdx < firstChunk - VS_PREFETCH_RADIUS || chunkIdx > lastChunk + VS_PREFETCH_RADIUS) {
        ctrl.abort();
        state.catalogInFlight.delete(chunkIdx);
      }
    }

    let missingVisible = false;
    for (let c = firstChunk; c <= lastChunk; c++) {
      if (!state.catalogChunks.has(c) && !state.catalogFailedChunks.has(c)) {
        missingVisible = true;
        fetchCatalogChunk(c, state.catalogGen, true);
      }
    }

    if (allowPrefetch && !missingVisible) {
      for (let d = 1; d <= VS_PREFETCH_RADIUS; d++) {
        const nextC = lastChunk + d;
        if (nextC <= maxChunk && !state.catalogChunks.has(nextC) && !state.catalogFailedChunks.has(nextC)) {
          fetchCatalogChunk(nextC, state.catalogGen, false);
        }
        const prevC = firstChunk - d;
        if (prevC >= 0 && !state.catalogChunks.has(prevC) && !state.catalogFailedChunks.has(prevC)) {
          fetchCatalogChunk(prevC, state.catalogGen, false);
        }
      }
    }
  }

  function hasMissingVisibleChunk() {
    if (!state.catalogInitialized || state.catalogTotal <= 0) return false;
    const { firstChunk, lastChunk } = getVisibleChunkBounds();
    for (let c = firstChunk; c <= lastChunk; c++) {
      if (!state.catalogChunks.has(c)) return true;
    }
    return false;
  }

  function buildCatalogQueryParams(limit, offset) {
    const params = new URLSearchParams();
    params.set("limit", String(limit));
    params.set("offset", String(offset));
    if (state.catalogSystem) params.set("system", state.catalogSystem);
    if (state.catalogReleaseType) {
      params.set("release_type", state.catalogReleaseType);
    } else if (state.catalogHideUnofficial) {
      params.set("hide_unofficial", "true");
    }
    const isSearch = state.catalogQuery.trim() !== "";
    let endpoint = "/v1/games";
    if (isSearch) {
      endpoint = "/v1/games/search";
      params.set("q", state.catalogQuery.trim());
    }
    return { endpoint, params };
  }

  async function fetchCatalogChunk(chunkIndex, gen, allowPrefetchAfter) {
    if (gen !== state.catalogGen) return;
    if (state.catalogChunks.has(chunkIndex) || state.catalogInFlight.has(chunkIndex)) return;

    const ctrl = new AbortController();
    state.catalogInFlight.set(chunkIndex, ctrl);

    const offset = chunkIndex * VS_CHUNK_SIZE;
    const { endpoint, params } = buildCatalogQueryParams(VS_CHUNK_SIZE, offset);

    try {
      const { resp, data } = await apiFetch(`${endpoint}?${params.toString()}`, { signal: ctrl.signal });
      if (state.catalogInFlight.get(chunkIndex) === ctrl) {
        state.catalogInFlight.delete(chunkIndex);
      }
      if (gen !== state.catalogGen) return;

      if (!resp.ok || !data) {
        const msg = (data && data.error && data.error.message) || `HTTP ${resp.status}`;
        state.catalogFailedChunks.add(chunkIndex);
        setCatalogError(`Catalog request failed: ${msg}`, () => {
          state.catalogFailedChunks.clear();
          if (!state.catalogInitialized) {
            fetchCatalogChunk(0, state.catalogGen, true);
          } else {
            ensureVisibleChunksLoaded(true);
          }
        });
        return;
      }

      const items = Array.isArray(data.items) ? data.items : [];
      const total = typeof data.total === "number" && Number.isFinite(data.total)
        ? data.total
        : offset + items.length;

      if (state.catalogInitialized && total !== state.catalogTotal) {
        // Total shifted during concurrent import; drop other chunks to avoid offset misalignment.
        state.catalogChunks.clear();
      }
      state.catalogTotal = total;
      state.catalogInitialized = true;
      state.catalogFailedChunks.delete(chunkIndex);
      putCachedChunk(chunkIndex, items);
      setCatalogError("", null);
      renderVirtualWindow();

      if (allowPrefetchAfter) {
        ensureVisibleChunksLoaded(true);
      }
    } catch (e) {
      if (state.catalogInFlight.get(chunkIndex) === ctrl) {
        state.catalogInFlight.delete(chunkIndex);
      }
      if (e.name === "AbortError" || gen !== state.catalogGen) return;
      state.catalogFailedChunks.add(chunkIndex);
      setCatalogError(`Catalog error: ${e.message}`, () => {
        state.catalogFailedChunks.clear();
        if (!state.catalogInitialized) {
          fetchCatalogChunk(0, state.catalogGen, true);
        } else {
          ensureVisibleChunksLoaded(true);
        }
      });
    }
  }

  async function jumpToLetter(letter) {
    if (state.catalogQuery.trim() !== "") return;
    if (state.catalogJumpAbort) {
      state.catalogJumpAbort.abort();
    }
    const ctrl = new AbortController();
    state.catalogJumpAbort = ctrl;
    const gen = state.catalogGen;

    const params = new URLSearchParams();
    params.set("letter", letter);
    if (state.catalogSystem) params.set("system", state.catalogSystem);
    if (state.catalogReleaseType) {
      params.set("release_type", state.catalogReleaseType);
    } else if (state.catalogHideUnofficial) {
      params.set("hide_unofficial", "true");
    }

    try {
      const { resp, data } = await apiFetch(`/v1/games/jump?${params.toString()}`, { signal: ctrl.signal });
      if (state.catalogJumpAbort === ctrl) state.catalogJumpAbort = null;
      if (gen !== state.catalogGen) return;
      if (!resp.ok || !data) {
        const msg = (data && data.error && data.error.message) || `HTTP ${resp.status}`;
        setCatalogError(`Letter jump failed: ${msg}`, () => jumpToLetter(letter));
        return;
      }

      const total = typeof data.total === "number" ? data.total : 0;
      if (state.catalogInitialized && total !== state.catalogTotal) {
        state.catalogChunks.clear();
        state.catalogCacheVersion += 1;
      }
      state.catalogTotal = total;
      state.catalogInitialized = true;
      setCatalogError("", null);

      if (total === 0) {
        renderVirtualWindow();
        return;
      }

      const vp = $("catalog-viewport");
      const canvas = $("catalog-canvas");
      const m0 = computeVirtualMetrics(total);
      // Set canvas height BEFORE setting scrollTop so the browser never clamps scrollTop to 0.
      if (canvas) canvas.style.height = `${m0.canvasHeight}px`;

      const targetRow = Math.min(Math.max(0, data.offset || 0), Math.max(0, total - 1));
      const targetLogicalTop = Math.min(m0.maxLogicalScroll, targetRow * VS_ROW_HEIGHT);
      const targetScrollTop = m0.contentHeight <= VS_MAX_SCROLL_HEIGHT
        ? targetLogicalTop
        : (m0.maxLogicalScroll > 0
          ? Math.min(m0.maxScrollTop, Math.ceil((targetLogicalTop / m0.maxLogicalScroll) * m0.maxScrollTop))
          : 0);

      window.clearTimeout(state.catalogScrollDebounce);
      state.catalogScrollDebounce = null;
      if (vp) {
        vp.scrollTop = targetScrollTop;
        state.lastCatalogScrollTop = targetScrollTop;
      }
      setActiveLetter(letter);
      renderVirtualWindow();

      const targetChunk = Math.floor(targetRow / VS_CHUNK_SIZE);
      ensureVisibleChunksLoaded(true);
      // When landing near the top of a chunk (e.g. clicking "B" to scroll up to "Axelay"), prefetch the preceding chunk right away.
      if (targetRow % VS_CHUNK_SIZE < 50 && targetChunk - 1 >= 0 && !state.catalogChunks.has(targetChunk - 1)) {
        fetchCatalogChunk(targetChunk - 1, gen, false);
      }
    } catch (e) {
      if (state.catalogJumpAbort === ctrl) state.catalogJumpAbort = null;
      if (e.name === "AbortError" || gen !== state.catalogGen) return;
      setCatalogError(`Letter jump error: ${e.message}`, () => jumpToLetter(letter));
    }
  }

  // --- Game Detail Modal ---
  async function openGameModal(gameId, triggerEl) {
    state.lastFocusedEl = triggerEl || document.activeElement;
    state.lastFocusedGameId = gameId;
    const modal = $("game-modal");
    const body = $("modal-body");
    $("modal-title").textContent = "Loading...";
    $("modal-subtitle").textContent = "";
    clear(body);
    body.appendChild(el("div", "muted", "Fetching game details..."));
    modal.classList.remove("hidden");
    $("modal-close").focus();

    try {
      const { resp, data } = await apiFetch(`/v1/games/${encodeURIComponent(String(gameId))}`);
      if (!resp.ok || !data) {
        clear(body);
        body.appendChild(el("div", "alert alert-error", `Failed to load game #${gameId} (HTTP ${resp.status})`));
        return;
      }
      renderGameModal(data);
    } catch (e) {
      clear(body);
      body.appendChild(el("div", "alert alert-error", `Error loading game: ${e.message}`));
    }
  }

  function renderGameModal(g) {
    $("modal-title").textContent = g.canonical_title || `Game #${g.id}`;
    const systemDisplay = formatSystemName(g.system_slug);
    const subParts = [systemDisplay];
    if (g.release_date) subParts.push(g.release_date);
    if (g.developer) subParts.push(g.developer);
    if (g.rating != null && Number.isFinite(g.rating)) {
      subParts.push(`Rating: ${Math.round(g.rating * 100)}%`);
    }
    $("modal-subtitle").textContent = subParts.join(" · ");

    const body = $("modal-body");
    clear(body);

    if (g.description) {
      body.appendChild(el("p", "detail-desc", g.description));
    }

    // Metadata KV
    const meta = el("div", "kv-list");
    const metaRows = [
      ["Canonical ID", String(g.id)],
      ["System", systemDisplay],
      ["Release Type", formatReleaseType(g.release_type)],
      ["Primary Source", formatSourceLabel(g.source)],
      ["Publisher", g.publisher || "—"],
      ["Players", g.players || "—"],
      ["Genres", Array.isArray(g.genres) && g.genres.length ? g.genres.join(", ") : "—"],
      ["Alt Titles", Array.isArray(g.alt_titles) && g.alt_titles.length ? g.alt_titles.join(" | ") : "—"],
      ["External IDs", [
        g.screenscraper_id ? `ScreenScraper=${g.screenscraper_id}` : null,
        g.igdb_id ? `IGDB=${g.igdb_id}` : null,
        g.steamgriddb_id ? `SteamGridDB=${g.steamgriddb_id}` : null,
        g.launchbox_id ? `LaunchBox=${g.launchbox_id}` : null,
      ].filter(Boolean).join(", ") || "—"],
    ];
    metaRows.forEach(([k, v]) => {
      const row = el("div", "kv-row");
      row.appendChild(el("span", "kv-key", k));
      row.appendChild(el("span", "kv-val", v));
      meta.appendChild(row);
    });
    body.appendChild(meta);

    // Provenance badges
    if (g.field_sources && Object.keys(g.field_sources).length > 0) {
      body.appendChild(el("div", "kpi-label", "Field Provenance"));
      const row = el("div", "badge-row");
      Object.keys(g.field_sources).sort().forEach((field) => {
        row.appendChild(el("span", "badge badge-muted", `${field}: ${formatSourceShortLabel(g.field_sources[field])}`));
      });
      body.appendChild(row);
    }

    // Cached Media Gallery (strictly fetch=false via URLSearchParams)
    const media = Array.isArray(g.media) ? g.media : [];
    body.appendChild(el("div", "kpi-label", `Cached Media (${media.length})`));
    if (media.length === 0) {
      body.appendChild(el("div", "muted", "No media blobs cached for this game yet."));
      return;
    }

    const seenUrls = new Set();
    const grid = el("div", "media-grid");
    media.forEach((m) => {
      const safeUrl = safeCacheOnlyMediaURL(m.url);
      if (!safeUrl || seenUrls.has(safeUrl)) return;
      seenUrls.add(safeUrl);

      const card = el("div", "media-card");
      const ct = (m.content_type || "").toLowerCase();
      if (m.category === "video" || ct.startsWith("video/")) {
        const video = document.createElement("video");
        video.controls = true;
        video.preload = "metadata";
        video.src = safeUrl;
        card.appendChild(video);
      } else if (m.category === "manual" || ct === "application/pdf") {
        const box = el("div", "media-link-box");
        const link = el("a", "btn btn-primary", "Open Cached Manual");
        link.href = safeUrl;
        link.target = "_blank";
        link.rel = "noopener noreferrer";
        box.appendChild(link);
        card.appendChild(box);
      } else {
        const img = document.createElement("img");
        img.loading = "lazy";
        img.alt = `${g.canonical_title} ${m.media_type}`;
        img.src = safeUrl;
        card.appendChild(img);
      }

      const cap = el("div", "media-caption");
      const label = m.esde_alias ? `${m.media_type} (${m.esde_alias})` : m.media_type;
      cap.appendChild(el("span", "", m.region ? `${label} · ${m.region}` : label));
      cap.appendChild(el("span", "", fmtBytes(m.size_bytes || 0)));
      card.appendChild(cap);
      grid.appendChild(card);
    });
    body.appendChild(grid);
  }

  function closeGameModal() {
    const modal = $("game-modal");
    if (modal.classList.contains("hidden")) return;
    // Pause and unload any playing video elements so audio stops immediately.
    modal.querySelectorAll("video").forEach((v) => {
      v.pause();
      v.removeAttribute("src");
      v.load();
    });
    modal.classList.add("hidden");
    let target = null;
    if (state.lastFocusedEl && state.lastFocusedEl.isConnected) {
      target = state.lastFocusedEl;
    } else if (state.lastFocusedGameId != null) {
      const win = $("catalog-window");
      if (win) target = win.querySelector(`[data-game-id="${String(state.lastFocusedGameId)}"]`);
    }
    if (!target) target = $("catalog-viewport");
    if (target && typeof target.focus === "function") {
      target.focus({ preventScroll: true });
    }
  }

  // --- Admin ---
  function adminHeaders(extra) {
    return Object.assign({ "X-API-Key": state.adminKey }, extra || {});
  }

  function setAdminLocked(msg, kind) {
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

  async function verifyAdminKey(candidateKey, silent) {
    const key = (candidateKey || "").trim();
    if (!key) return;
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
        if (data) {
          state.lastStats = data;
          renderStats(data);
        }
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
    }
  }

  function syncPrewarmButtons(pw) {
    const active = isPrewarmActive(pw);
    $("pw-start-btn").disabled = active;
    $("pw-cancel-btn").classList.toggle("hidden", !active);
    if (active) {
      startPrewarmPolling();
    } else {
      stopPrewarmPolling();
    }
  }

  async function loadAdminPrewarmStatus() {
    if (!state.adminUnlocked) return;
    try {
      const { resp, data } = await apiFetch("/v1/admin/prewarm", { headers: adminHeaders() });
      if (resp.status === 401 || resp.status === 403) {
        setAdminLocked("Admin session expired or rejected.", "error");
        return;
      }
      if (resp.ok && data) {
        renderPrewarmBlock(data, $("admin-prewarm-badge"), $("admin-prewarm-status"));
        renderPrewarmBlock(data, $("prewarm-state-badge"), $("prewarm-overview-body"));
        syncPrewarmButtons(data);
      }
    } catch (_) {
      // ignore transient error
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

  // --- Wire Events ---
  function initEvents() {
    document.querySelectorAll(".tab").forEach((btn) => {
      btn.addEventListener("click", () => switchTab(btn.dataset.tab));
    });

    $("health-pill").addEventListener("click", () => {
      loadHealthAndStats();
    });

    $("refresh-btn").addEventListener("click", () => {
      loadHealthAndStats();
      loadSystems();
      if (state.activeTab === "catalog") resetCatalog();
    });

    $("catalog-search").addEventListener("input", (ev) => {
      state.catalogQuery = ev.target.value;
      window.clearTimeout(state.catalogSearchDebounce);
      state.catalogSearchDebounce = window.setTimeout(resetCatalog, 220);
    });

    // Searchable alphabetical Systems combobox
    const sysWrap = $("catalog-system-wrap");
    const sysInput = $("catalog-system-input");
    const sysClear = $("catalog-system-clear");

    if (sysInput) {
      sysInput.addEventListener("focus", () => {
        openSystemCombobox(false);
        sysInput.select();
      });
      sysInput.addEventListener("click", () => {
        if (!state.comboOpen) openSystemCombobox(false);
      });
      sysInput.addEventListener("input", () => {
        state.comboActiveIndex = 0;
        openSystemCombobox(true);
      });
      sysInput.addEventListener("keydown", (ev) => {
        if (ev.key === "ArrowDown") {
          ev.preventDefault();
          if (!state.comboOpen) {
            openSystemCombobox(false);
          } else {
            setComboActiveIndex(state.comboActiveIndex + 1, true);
          }
        } else if (ev.key === "ArrowUp") {
          ev.preventDefault();
          if (!state.comboOpen) {
            openSystemCombobox(false);
          } else {
            setComboActiveIndex(state.comboActiveIndex - 1, true);
          }
        } else if (ev.key === "Enter") {
          if (state.comboOpen && state.comboItems.length > 0) {
            ev.preventDefault();
            const pick = state.comboItems[Math.max(0, state.comboActiveIndex)];
            if (pick) selectSystemOption(pick.slug);
          }
        } else if (ev.key === "Escape") {
          if (state.comboOpen) {
            ev.preventDefault();
            ev.stopPropagation();
            closeSystemCombobox(true);
          }
        }
      });
    }

    if (sysWrap) {
      sysWrap.addEventListener("focusout", (ev) => {
        if (!sysWrap.contains(ev.relatedTarget)) {
          closeSystemCombobox(true);
        }
      });
    }

    document.addEventListener("mousedown", (ev) => {
      if (state.comboOpen && sysWrap && !sysWrap.contains(ev.target)) {
        closeSystemCombobox(true);
      }
    });

    if (sysClear) {
      sysClear.addEventListener("click", () => {
        selectSystemOption("");
      });
    }

    $("catalog-release-type").addEventListener("change", (ev) => {
      state.catalogReleaseType = ev.target.value;
      syncCatalogFilterControls();
      resetCatalog();
    });

    $("catalog-hide-unofficial").addEventListener("change", (ev) => {
      state.catalogHideUnofficial = ev.target.checked;
      resetCatalog();
    });

    $("catalog-clear").addEventListener("click", () => {
      state.catalogQuery = "";
      state.catalogSystem = "";
      state.catalogReleaseType = "";
      state.catalogHideUnofficial = true;
      closeSystemCombobox(false);
      syncCatalogFilterControls();
      resetCatalog();
    });

    $("catalog-top-btn").addEventListener("click", () => {
      const vp = $("catalog-viewport");
      if (!vp) return;
      vp.scrollTop = 0;
      state.lastCatalogScrollTop = 0;
      renderVirtualWindow();
      ensureVisibleChunksLoaded(true);
    });

    const vp = $("catalog-viewport");
    const headerWrap = $("catalog-header-wrap");
    if (vp) {
      // Normalize mouse-wheel speed to 1:1 row speed when virtual canvas height is scaled down
      // so scrolling 213k unfiltered rows feels identical to scrolling a single system.
      vp.addEventListener("wheel", (ev) => {
        if (ev.ctrlKey || !state.catalogInitialized || state.catalogTotal <= 0) return;
        if (Math.abs(ev.deltaX) > Math.abs(ev.deltaY)) return;
        const m = computeVirtualMetrics(state.catalogTotal);
        if (m.contentHeight <= VS_MAX_SCROLL_HEIGHT || m.maxLogicalScroll <= 0 || m.maxScrollTop <= 0) return;

        let dy = ev.deltaY;
        if (ev.deltaMode === 1) dy *= VS_ROW_HEIGHT;
        else if (ev.deltaMode === 2) dy *= m.viewportHeight;
        if (dy === 0) return;

        // Allow native page scroll chaining at the very top/bottom edges.
        if (dy < 0 && vp.scrollTop <= 0) return;
        if (dy > 0 && vp.scrollTop >= m.maxScrollTop) return;

        ev.preventDefault();
        const scaledDelta = dy * (m.maxScrollTop / m.maxLogicalScroll) + state.wheelRemainder;
        const step = scaledDelta > 0 ? Math.floor(scaledDelta) : Math.ceil(scaledDelta);
        state.wheelRemainder = scaledDelta - step;
        if (step !== 0) {
          vp.scrollTop = Math.max(0, Math.min(m.maxScrollTop, vp.scrollTop + step));
        }
      }, { passive: false });

      vp.addEventListener("scroll", () => {
        state.lastCatalogScrollTop = vp.scrollTop;
        if (headerWrap && headerWrap.scrollLeft !== vp.scrollLeft) {
          headerWrap.scrollLeft = vp.scrollLeft;
        }
        if (!state.catalogScrollRAF) {
          state.catalogScrollRAF = window.requestAnimationFrame(() => {
            state.catalogScrollRAF = 0;
            renderVirtualWindow();
          });
        }
        // If the visible rows are already cached, proactively prefetch ±2 adjacent chunks immediately
        // so normal wheel scrolling never hits skeletons. Debounce only when scrubbing over uncached chunks.
        if (!hasMissingVisibleChunk()) {
          ensureVisibleChunksLoaded(true);
        } else {
          window.clearTimeout(state.catalogScrollDebounce);
          state.catalogScrollDebounce = window.setTimeout(() => {
            ensureVisibleChunksLoaded(true);
          }, VS_SCROLL_DEBOUNCE_MS);
        }
      }, { passive: true });

      if (typeof window.ResizeObserver === "function") {
        const ro = new window.ResizeObserver(() => {
          syncHeaderScrollbarGutter();
          if (state.activeTab === "catalog" && state.catalogInitialized) {
            renderVirtualWindow();
            ensureVisibleChunksLoaded(true);
          }
        });
        ro.observe(vp);
      } else {
        window.addEventListener("resize", () => {
          syncHeaderScrollbarGutter();
          if (state.activeTab === "catalog" && state.catalogInitialized) {
            renderVirtualWindow();
            ensureVisibleChunksLoaded(true);
          }
        });
      }
      syncHeaderScrollbarGutter();
    }

    $("systems-filter").addEventListener("input", renderSystemsTable);
    $("systems-populated-only").addEventListener("change", renderSystemsTable);

    $("modal-close").addEventListener("click", closeGameModal);
    $("game-modal").addEventListener("click", (ev) => {
      if (ev.target === $("game-modal")) closeGameModal();
    });
    document.addEventListener("keydown", (ev) => {
      if (ev.key === "Escape") closeGameModal();
    });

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
        const { resp, data } = await apiFetch("/v1/admin/sweep", {
          method: "POST",
          headers: adminHeaders(),
        });
        if (resp.status === 401 || resp.status === 403) {
          setAdminLocked("Admin key rejected.", "error");
          return;
        }
        if (resp.ok && data) {
          showAlert(resBox, `Sweep complete: purged ${fmtInt(data.expired_rows_purged || 0)} expired rows, evicted ${fmtInt(data.blobs_evicted || 0)} media blobs.`, "ok");
          loadHealthAndStats();
        } else {
          const msg = (data && data.error && data.error.message) || `HTTP ${resp.status}`;
          showAlert(resBox, `Sweep failed: ${msg}`, "error");
        }
      } catch (e) {
        showAlert(resBox, `Sweep failed: ${e.message}`, "error");
      } finally {
        btn.disabled = false;
      }
    });

    $("prewarm-form").addEventListener("submit", async (ev) => {
      ev.preventDefault();
      const msgBox = $("admin-prewarm-msg");
      showAlert(msgBox, "", "");
      const mediaRaw = ($("pw-media").value || "").trim();
      const mediaTypes = mediaRaw ? mediaRaw.split(",").map((s) => s.trim()).filter(Boolean) : [];
      const payload = {
        mode: "missing_db",
        provider: $("pw-provider").value,
        system: $("pw-system").value,
        media_types: mediaTypes,
        limit: parseInt($("pw-limit").value, 10) || 0,
        daemon: $("pw-daemon").checked,
      };
      try {
        const { resp, data } = await apiFetch("/v1/admin/prewarm", {
          method: "POST",
          headers: adminHeaders({ "Content-Type": "application/json" }),
          body: JSON.stringify(payload),
        });
        if (resp.status === 401 || resp.status === 403) {
          setAdminLocked("Admin key rejected.", "error");
          return;
        }
        if (resp.ok && data) {
          showAlert(msgBox, `Pre-warm job ${data.job_id || ""} started.`, "ok");
          renderPrewarmBlock(data, $("admin-prewarm-badge"), $("admin-prewarm-status"));
          renderPrewarmBlock(data, $("prewarm-state-badge"), $("prewarm-overview-body"));
          syncPrewarmButtons(data);
        } else {
          const msg = (data && data.error && data.error.message) || `HTTP ${resp.status}`;
          showAlert(msgBox, `Failed to start pre-warm: ${msg}`, "error");
        }
      } catch (e) {
        showAlert(msgBox, `Failed to start pre-warm: ${e.message}`, "error");
      }
    });

    $("pw-cancel-btn").addEventListener("click", async () => {
      const msgBox = $("admin-prewarm-msg");
      try {
        const { resp, data } = await apiFetch("/v1/admin/prewarm", {
          method: "DELETE",
          headers: adminHeaders(),
        });
        if (resp.status === 401 || resp.status === 403) {
          setAdminLocked("Admin key rejected.", "error");
          return;
        }
        if (resp.ok && data && data.status) {
          showAlert(msgBox, data.canceled ? "Pre-warm job cancellation requested." : "No active job to cancel.", "ok");
          renderPrewarmBlock(data.status, $("admin-prewarm-badge"), $("admin-prewarm-status"));
          renderPrewarmBlock(data.status, $("prewarm-state-badge"), $("prewarm-overview-body"));
          syncPrewarmButtons(data.status);
        }
      } catch (e) {
        showAlert(msgBox, `Cancel failed: ${e.message}`, "error");
      }
    });
  }

  function boot() {
    initAlphaBar();
    initEvents();
    syncCatalogFilterControls();
    loadHealthAndStats();
    loadSystems();
    if (state.adminKey) {
      verifyAdminKey(state.adminKey, true);
    }
    state.overviewTimer = window.setInterval(() => {
      if (document.visibilityState === "visible" && state.activeTab === "overview") {
        loadHealthAndStats();
      }
    }, 15000);
  }

  document.addEventListener("DOMContentLoaded", boot);
})();
