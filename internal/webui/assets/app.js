"use strict";

(function () {
  const SESSION_KEY = "retrocache_admin_api_key";
  const PAGE_SIZE = 25;

  const state = {
    activeTab: "overview",
    systems: [],
    lastStats: null,
    catalogQuery: "",
    catalogSystem: "",
    catalogReleaseType: "",
    catalogHideUnofficial: true,
    catalogOffset: 0,
    catalogReqSeq: 0,
    catalogAbort: null,
    adminKey: sessionStorage.getItem(SESSION_KEY) || "",
    adminUnlocked: false,
    lastFocusedEl: null,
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

  function releaseTypeBadge(rt) {
    if (!rt) return null;
    const labels = {
      official: ["Official", "badge-ok"],
      rom_hack: ["ROM Hack", "badge-warn"],
      homebrew: ["Homebrew", "badge-accent"],
      unlicensed: ["Unlicensed", "badge-danger"],
      prototype: ["Prototype", "badge-warn"],
      demo: ["Demo", "badge-muted"],
      bios: ["BIOS", "badge-muted"],
    };
    const [label, cls] = labels[rt] || [rt, "badge-muted"];
    return el("span", `badge ${cls}`, label);
  }

  function syncCatalogFilterControls() {
    $("catalog-search").value = state.catalogQuery;
    $("catalog-system").value = state.catalogSystem;
    $("catalog-release-type").value = state.catalogReleaseType;
    const hideBox = $("catalog-hide-unofficial");
    hideBox.checked = state.catalogHideUnofficial;
    hideBox.disabled = state.catalogReleaseType !== "";
  }

  // --- Tabs ---
  function switchTab(tabName) {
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
      loadCatalog();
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
    try {
      const { resp, data } = await apiFetch("/v1/health");
      if (resp.ok && data && data.status === "ok") {
        healthPill.className = "pill pill-ok";
        healthPill.textContent = "Healthy";
      } else {
        healthPill.className = "pill pill-danger";
        healthPill.textContent = "Degraded";
      }
    } catch (_) {
      healthPill.className = "pill pill-danger";
      healthPill.textContent = "Unreachable";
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
      ["Requests Today", maxDay > 0 ? `${fmtInt(reqToday)} / ${fmtInt(maxDay)} (${pct}%)` : `${fmtInt(reqToday)} (limit unknown until first upstream call)`],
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
      top.appendChild(el("span", "provider-name", name));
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
        row.appendChild(el("span", "kv-val", v));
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

  // --- Systems ---
  async function loadSystems() {
    try {
      const { resp, data } = await apiFetch("/v1/systems");
      if (!resp.ok || !data || !Array.isArray(data.systems)) return;
      state.systems = data.systems.slice().sort((a, b) => (b.game_count - a.game_count) || a.display_name.localeCompare(b.display_name));
      populateSystemSelect($("catalog-system"), true);
      populateSystemSelect($("pw-system"), false);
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
    state.systems.forEach((sys) => {
      const opt = document.createElement("option");
      opt.value = sys.slug;
      opt.textContent = includeCount
        ? `${sys.display_name} (${fmtInt(sys.game_count)})`
        : `${sys.display_name} (${sys.slug})`;
      selectEl.appendChild(opt);
    });
    selectEl.value = prev;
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
        state.catalogOffset = 0;
        syncCatalogFilterControls();
        switchTab("catalog");
      });
      actTd.appendChild(btn);
      tr.appendChild(actTd);
      tbody.appendChild(tr);
    });
  }

  // --- Catalog ---
  async function loadCatalog() {
    if (state.catalogAbort) {
      state.catalogAbort.abort();
    }
    const ctrl = new AbortController();
    state.catalogAbort = ctrl;
    const reqSeq = ++state.catalogReqSeq;

    const params = new URLSearchParams();
    params.set("limit", String(PAGE_SIZE));
    params.set("offset", String(state.catalogOffset));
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

    const errBox = $("catalog-error");
    $("catalog-summary").textContent = "Loading...";
    try {
      const { resp, data } = await apiFetch(`${endpoint}?${params.toString()}`, { signal: ctrl.signal });
      if (reqSeq !== state.catalogReqSeq) return;
      if (!resp.ok || !data) {
        const msg = (data && data.error && data.error.message) || `HTTP ${resp.status}`;
        showAlert(errBox, `Catalog request failed: ${msg}`, "error");
        return;
      }
      showAlert(errBox, "", "");
      renderCatalogTable(data.items || [], !!data.has_more, isSearch);
    } catch (e) {
      if (e.name === "AbortError") return;
      if (reqSeq !== state.catalogReqSeq) return;
      showAlert(errBox, `Catalog error: ${e.message}`, "error");
    }
  }

  function renderCatalogTable(items, hasMore, isSearch) {
    const tbody = $("catalog-tbody");
    clear(tbody);

    const pageNum = Math.floor(state.catalogOffset / PAGE_SIZE) + 1;
    $("catalog-page").textContent = `Page ${pageNum}`;
    $("catalog-prev").disabled = state.catalogOffset === 0;
    $("catalog-next").disabled = !hasMore;

    const modeLabel = isSearch ? `Search results for "${state.catalogQuery.trim()}"` : "Browsing catalog";
    $("catalog-summary").textContent = `${modeLabel} — showing ${items.length} game(s)`;

    if (items.length === 0) {
      const tr = document.createElement("tr");
      const td = el("td", "muted", "No games found.");
      td.colSpan = 6;
      tr.appendChild(td);
      tbody.appendChild(tr);
      return;
    }

    items.forEach((g) => {
      const tr = document.createElement("tr");
      tr.className = "clickable";
      tr.tabIndex = 0;
      tr.addEventListener("click", () => openGameModal(g.id, tr));
      tr.addEventListener("keydown", (ev) => {
        if (ev.key === "Enter" || ev.key === " ") {
          ev.preventDefault();
          openGameModal(g.id, tr);
        }
      });

      const titleTd = document.createElement("td");
      const titleWrap = el("div", "title-cell");
      titleWrap.appendChild(el("span", "", g.canonical_title));
      const rtBadge = releaseTypeBadge(g.release_type);
      if (rtBadge) titleWrap.appendChild(rtBadge);
      titleTd.appendChild(titleWrap);
      tr.appendChild(titleTd);
      const sysTd = document.createElement("td");
      sysTd.appendChild(el("code", "", g.system_slug));
      tr.appendChild(sysTd);
      tr.appendChild(el("td", "", g.release_date || "—"));
      tr.appendChild(el("td", "", g.developer || "—"));

      const srcTd = document.createElement("td");
      srcTd.appendChild(el("span", "badge badge-muted", g.source || "—"));
      tr.appendChild(srcTd);

      const idsTd = document.createElement("td");
      const idRow = el("div", "badge-row");
      if (g.screenscraper_id) idRow.appendChild(el("span", "badge badge-accent", `SS:${g.screenscraper_id}`));
      if (g.igdb_id) idRow.appendChild(el("span", "badge badge-ok", `IGDB:${g.igdb_id}`));
      if (g.steamgriddb_id) idRow.appendChild(el("span", "badge badge-warn", `SGDB:${g.steamgriddb_id}`));
      if (g.launchbox_id) idRow.appendChild(el("span", "badge badge-muted", `LB:${g.launchbox_id}`));
      if (!idRow.firstChild) idRow.appendChild(el("span", "muted", "—"));
      idsTd.appendChild(idRow);
      tr.appendChild(idsTd);

      tbody.appendChild(tr);
    });
  }

  // --- Game Detail Modal ---
  async function openGameModal(gameId, triggerEl) {
    state.lastFocusedEl = triggerEl || document.activeElement;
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
    const subParts = [g.system_slug];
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
      ["Release Type", g.release_type || "unclassified"],
      ["Primary Source", g.source || "—"],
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
        row.appendChild(el("span", "badge badge-muted", `${field}: ${g.field_sources[field]}`));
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
    if (state.lastFocusedEl && typeof state.lastFocusedEl.focus === "function") {
      state.lastFocusedEl.focus();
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

    $("refresh-btn").addEventListener("click", () => {
      loadHealthAndStats();
      loadSystems();
      if (state.activeTab === "catalog") loadCatalog();
    });

    let searchDebounce = null;
    $("catalog-search").addEventListener("input", (ev) => {
      state.catalogQuery = ev.target.value;
      state.catalogOffset = 0;
      window.clearTimeout(searchDebounce);
      searchDebounce = window.setTimeout(loadCatalog, 220);
    });

    $("catalog-system").addEventListener("change", (ev) => {
      state.catalogSystem = ev.target.value;
      state.catalogOffset = 0;
      loadCatalog();
    });

    $("catalog-release-type").addEventListener("change", (ev) => {
      state.catalogReleaseType = ev.target.value;
      state.catalogOffset = 0;
      syncCatalogFilterControls();
      loadCatalog();
    });

    $("catalog-hide-unofficial").addEventListener("change", (ev) => {
      state.catalogHideUnofficial = ev.target.checked;
      state.catalogOffset = 0;
      loadCatalog();
    });

    $("catalog-clear").addEventListener("click", () => {
      state.catalogQuery = "";
      state.catalogSystem = "";
      state.catalogReleaseType = "";
      state.catalogHideUnofficial = true;
      state.catalogOffset = 0;
      syncCatalogFilterControls();
      loadCatalog();
    });

    $("catalog-prev").addEventListener("click", () => {
      state.catalogOffset = Math.max(0, state.catalogOffset - PAGE_SIZE);
      loadCatalog();
    });

    $("catalog-next").addEventListener("click", () => {
      state.catalogOffset += PAGE_SIZE;
      loadCatalog();
    });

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
