import {
  ALPHA_LETTERS,
  VS_ROW_HEIGHT,
  VS_MAX_SCROLL_HEIGHT,
  VS_CHUNK_SIZE,
  VS_OVERSCAN,
  VS_PREFETCH_RADIUS,
  VS_MAX_CACHED_CHUNKS,
  VS_SCROLL_DEBOUNCE_MS,
  state,
  formatSourceLabel,
  formatSystemName,
  letterForTitle,
} from "./state.js";
import { $, el, fmtInt, releaseTypeBadge } from "./dom.js";
import { apiFetch, extractApiError } from "./api.js";
import { closeSystemCombobox, initComboboxEvents } from "./combobox.js";
import { openGameModal } from "./modal.js";

export function flushPendingSearchInput() {
  if (state.catalogSearchDebounce !== null) {
    window.clearTimeout(state.catalogSearchDebounce);
    state.catalogSearchDebounce = null;
    const searchEl = $("catalog-search");
    if (searchEl) state.catalogQuery = searchEl.value;
  }
}

export function syncCatalogFilterControls() {
  flushPendingSearchInput();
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

export function resetCatalogFilters({ system = "" } = {}) {
  if (state.catalogSearchDebounce !== null) {
    window.clearTimeout(state.catalogSearchDebounce);
    state.catalogSearchDebounce = null;
  }
  state.catalogQuery = "";
  state.catalogSystem = system;
  state.catalogReleaseType = "";
  state.catalogHideUnofficial = true;
  closeSystemCombobox(false);
  syncCatalogFilterControls();
}

export function initAlphaBar() {
  const bar = $("catalog-alpha-bar");
  if (!bar) return;
  bar.replaceChildren(...ALPHA_LETTERS.map((letter) =>
    el("button", {
      type: "button",
      className: "alpha-btn",
      dataset: { letter },
      title: letter === "#" ? "Jump to start (# / digits / symbols)" : `Jump to titles starting with ${letter}`,
      attrs: { "aria-pressed": "false" },
    }, letter),
  ));
}

function setActiveLetter(letter) {
  if (state.lastActiveLetter === letter) return;
  state.lastActiveLetter = letter;
  const bar = $("catalog-alpha-bar");
  if (!bar) return;
  for (const btn of bar.querySelectorAll(".alpha-btn")) {
    const active = letter !== "" && btn.dataset.letter === letter;
    btn.classList.toggle("active", active);
    btn.setAttribute("aria-pressed", active ? "true" : "false");
  }
}

export function syncHeaderScrollbarGutter() {
  const vp = $("catalog-viewport");
  const headerWrap = $("catalog-header-wrap");
  if (!vp || !headerWrap) return;
  headerWrap.style.paddingRight = `${Math.max(0, vp.offsetWidth - vp.clientWidth)}px`;
}

function setCatalogError(msg, retryFn) {
  const errBox = $("catalog-error");
  if (!errBox) return;
  if (!msg) {
    errBox.replaceChildren();
    errBox.classList.add("hidden");
    return;
  }
  errBox.classList.remove("hidden");
  const nodes = [el("span", "", msg)];
  if (typeof retryFn === "function") {
    const retryBtn = el("button", { type: "button", className: "btn btn-ghost btn-sm" }, "Retry");
    retryBtn.addEventListener("click", () => {
      setCatalogError("", null);
      retryFn();
    });
    nodes.push(retryBtn);
  }
  errBox.replaceChildren(...nodes);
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
  for (const ctrl of state.catalogInFlight.values()) ctrl.abort();
  state.catalogInFlight.clear();
  if (state.catalogJumpAbort) {
    state.catalogJumpAbort.abort();
    state.catalogJumpAbort = null;
  }
}

function invalidateChunksOnTotalShift(excludeChunkIdx = -1) {
  for (const [idx, ctrl] of state.catalogInFlight.entries()) {
    if (idx !== excludeChunkIdx) {
      ctrl.abort();
      state.catalogInFlight.delete(idx);
    }
  }
  state.catalogChunks.clear();
  state.catalogFailedChunks.clear();
  state.catalogCacheVersion += 1;
}

export function resetCatalog() {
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

function hasFailedVisibleChunk() {
  if (state.catalogFailedChunks.size === 0) return false;
  if (!state.catalogInitialized || state.catalogTotal <= 0) return true;
  const { firstChunk, lastChunk } = getVisibleChunkBounds();
  for (let c = firstChunk; c <= lastChunk; c++) {
    if (state.catalogFailedChunks.has(c)) return true;
  }
  return false;
}

function putCachedChunk(chunkIndex, items) {
  if (state.catalogChunks.has(chunkIndex)) state.catalogChunks.delete(chunkIndex);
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
    total, viewportHeight, contentHeight, canvasHeight, maxScrollTop,
    clampedScrollTop, maxLogicalScroll, logicalScrollTop,
    firstRow, visibleEndRow, startRow, endRow, offsetY,
  };
}

function buildSkeletonRow() {
  return el("div", { className: "vs-row vs-skeleton", attrs: { "aria-hidden": "true" } },
    ...["vs-skel-lg", "vs-skel-sm", "vs-skel-sm", "vs-skel-md", "vs-skel-sm", "vs-skel-md"].map((cls) =>
      el("div", "vs-cell", el("span", `vs-skel-bar ${cls}`)),
    ),
  );
}

function buildGameRow(g, rowIndex) {
  const ids = [
    g.screenscraper_id && el("span", "badge badge-accent", `SS:${g.screenscraper_id}`),
    g.igdb_id && el("span", "badge badge-ok", `IGDB:${g.igdb_id}`),
    g.steamgriddb_id && el("span", "badge badge-warn", `SGDB:${g.steamgriddb_id}`),
    g.launchbox_id && el("span", "badge badge-muted", `LB:${g.launchbox_id}`),
  ].filter(Boolean);
  if (ids.length === 0) ids.push(el("span", "muted", "—"));

  return el("div", {
    className: "vs-row",
    tabIndex: 0,
    dataset: { gameId: String(g.id) },
    attrs: { role: "row", "aria-rowindex": String(rowIndex + 2) },
  },
    el("div", { className: "vs-cell vs-title-cell", attrs: { role: "cell" } },
      el("span", { className: "vs-title-text", title: g.canonical_title }, g.canonical_title),
      releaseTypeBadge(g.release_type),
    ),
    el("div", { className: "vs-cell", attrs: { role: "cell" } },
      el("code", { title: formatSystemName(g.system_slug) }, g.system_slug),
    ),
    el("div", { className: "vs-cell vs-date", attrs: { role: "cell" } }, g.release_date || "—"),
    el("div", { className: "vs-cell", title: g.developer || undefined, attrs: { role: "cell" } }, g.developer || "—"),
    el("div", { className: "vs-cell", attrs: { role: "cell" } },
      el("span", { className: "badge badge-muted", title: formatSourceLabel(g.source) }, formatSourceLabel(g.source, true)),
    ),
    el("div", { className: "vs-cell vs-ids", attrs: { role: "cell" } }, ...ids),
  );
}

export function renderVirtualWindow() {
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
      const frag = document.createDocumentFragment();
      for (let i = 0; i < skelCount; i++) frag.appendChild(buildSkeletonRow());
      win.replaceChildren(frag);
      state.lastRenderedRange = { mode: "loading", start: 0, end: skelCount - 1, version: state.catalogCacheVersion };
    }
    return;
  }

  const total = state.catalogTotal;
  if (total === 0) {
    canvas.style.height = "0px";
    win.style.transform = "translateY(0px)";
    win.replaceChildren();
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

  if (topBtn) topBtn.classList.toggle("hidden", m.clampedScrollTop <= VS_ROW_HEIGHT * 2);
  if (summaryEl) {
    const noun = total === 1 ? "game" : "games";
    const prefix = isSearch ? `Search "${state.catalogQuery.trim()}" — ` : "";
    summaryEl.textContent = `${prefix}Viewing ${fmtInt(m.firstRow + 1)}–${fmtInt(m.visibleEndRow)} of ${fmtInt(total)} ${noun}`;
  }

  if (!isSearch) {
    const firstGame = getCachedGame(m.firstRow);
    if (firstGame) setActiveLetter(letterForTitle(firstGame.canonical_title));
  }

  const prev = state.lastRenderedRange;
  if (prev && prev.mode === "rows" && prev.start === m.startRow && prev.end === m.endRow && prev.version === state.catalogCacheVersion) {
    return;
  }

  const frag = document.createDocumentFragment();
  for (let i = m.startRow; i <= m.endRow; i++) {
    const g = getCachedGame(i);
    frag.appendChild(g ? buildGameRow(g, i) : buildSkeletonRow());
  }
  win.replaceChildren(frag);
  state.lastRenderedRange = { mode: "rows", start: m.startRow, end: m.endRow, version: state.catalogCacheVersion };
}

export function ensureVisibleChunksLoaded(allowPrefetch) {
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
      for (const candidate of [lastChunk + d, firstChunk - d]) {
        if (candidate >= 0 && candidate <= maxChunk && !state.catalogChunks.has(candidate) && !state.catalogFailedChunks.has(candidate)) {
          fetchCatalogChunk(candidate, state.catalogGen, false);
        }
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

function appendCatalogFilterParams(params) {
  if (state.catalogSystem) params.set("system", state.catalogSystem);
  if (state.catalogReleaseType) {
    params.set("release_type", state.catalogReleaseType);
  } else if (state.catalogHideUnofficial) {
    params.set("hide_unofficial", "true");
  }
}

function buildCatalogQueryParams(limit, offset) {
  const params = new URLSearchParams();
  params.set("limit", String(limit));
  params.set("offset", String(offset));
  appendCatalogFilterParams(params);
  const q = state.catalogQuery.trim();
  if (q !== "") {
    params.set("q", q);
    return { endpoint: "/v1/games/search", params };
  }
  return { endpoint: "/v1/games", params };
}

function retryCatalogChunks() {
  state.catalogFailedChunks.clear();
  if (!state.catalogInitialized) fetchCatalogChunk(0, state.catalogGen, true);
  else ensureVisibleChunksLoaded(true);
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
    if (gen !== state.catalogGen) return;

    if (!resp.ok || !data) {
      state.catalogFailedChunks.add(chunkIndex);
      setCatalogError(`Catalog request failed: ${extractApiError(resp, data)}`, retryCatalogChunks);
      return;
    }

    const items = Array.isArray(data.items) ? data.items : [];
    const total = typeof data.total === "number" && Number.isFinite(data.total)
      ? data.total
      : offset + items.length;

    if (state.catalogInitialized && total !== state.catalogTotal) {
      // Total shifted during concurrent import; drop stale chunks and abort outdated fetches.
      invalidateChunksOnTotalShift(chunkIndex);
    }
    state.catalogTotal = total;
    state.catalogInitialized = true;
    state.catalogFailedChunks.delete(chunkIndex);
    putCachedChunk(chunkIndex, items);
    if (!hasFailedVisibleChunk()) setCatalogError("", null);
    renderVirtualWindow();

    if (allowPrefetchAfter) ensureVisibleChunksLoaded(true);
  } catch (e) {
    if (e.name === "AbortError" || gen !== state.catalogGen) return;
    state.catalogFailedChunks.add(chunkIndex);
    setCatalogError(`Catalog error: ${e.message}`, retryCatalogChunks);
  } finally {
    if (state.catalogInFlight.get(chunkIndex) === ctrl) {
      state.catalogInFlight.delete(chunkIndex);
    }
  }
}

async function jumpToLetter(letter) {
  flushPendingSearchInput();
  if (state.catalogQuery.trim() !== "") return;
  if (state.catalogJumpAbort) state.catalogJumpAbort.abort();
  const ctrl = new AbortController();
  state.catalogJumpAbort = ctrl;
  const gen = state.catalogGen;

  const params = new URLSearchParams();
  params.set("letter", letter);
  appendCatalogFilterParams(params);

  try {
    const { resp, data } = await apiFetch(`/v1/games/jump?${params.toString()}`, { signal: ctrl.signal });
    if (gen !== state.catalogGen) return;
    if (!resp.ok || !data) {
      setCatalogError(`Letter jump failed: ${extractApiError(resp, data)}`, () => jumpToLetter(letter));
      return;
    }

    const total = typeof data.total === "number" ? data.total : 0;
    if (state.catalogInitialized && total !== state.catalogTotal) {
      invalidateChunksOnTotalShift();
    }
    state.catalogTotal = total;
    state.catalogInitialized = true;
    if (!hasFailedVisibleChunk()) setCatalogError("", null);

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
    if (e.name === "AbortError" || gen !== state.catalogGen) return;
    setCatalogError(`Letter jump error: ${e.message}`, () => jumpToLetter(letter));
  } finally {
    if (state.catalogJumpAbort === ctrl) state.catalogJumpAbort = null;
  }
}

export function initCatalogEvents() {
  initComboboxEvents((slug) => {
    flushPendingSearchInput();
    const changed = state.catalogSystem !== slug;
    state.catalogSystem = slug;
    closeSystemCombobox(true);
    syncCatalogFilterControls();
    if (changed) resetCatalog();
  });

  $("catalog-search").addEventListener("input", (ev) => {
    const nextValue = ev.target.value;
    window.clearTimeout(state.catalogSearchDebounce);
    state.catalogSearchDebounce = window.setTimeout(() => {
      state.catalogSearchDebounce = null;
      state.catalogQuery = nextValue;
      resetCatalog();
    }, 220);
  });

  $("catalog-release-type").addEventListener("change", (ev) => {
    flushPendingSearchInput();
    state.catalogReleaseType = ev.target.value;
    syncCatalogFilterControls();
    resetCatalog();
  });

  $("catalog-hide-unofficial").addEventListener("change", (ev) => {
    flushPendingSearchInput();
    state.catalogHideUnofficial = ev.target.checked;
    resetCatalog();
  });

  $("catalog-clear").addEventListener("click", () => {
    resetCatalogFilters();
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

  // Event delegation for alpha jump bar and virtual catalog rows
  const alphaBar = $("catalog-alpha-bar");
  if (alphaBar) {
    alphaBar.addEventListener("click", (ev) => {
      const btn = ev.target.closest(".alpha-btn");
      if (btn && btn.dataset.letter) jumpToLetter(btn.dataset.letter);
    });
  }

  const win = $("catalog-window");
  if (win) {
    win.addEventListener("click", (ev) => {
      const row = ev.target.closest(".vs-row[data-game-id]");
      if (row) openGameModal(Number(row.dataset.gameId), row);
    });
    win.addEventListener("keydown", (ev) => {
      if (ev.key !== "Enter" && ev.key !== " ") return;
      const row = ev.target.closest(".vs-row[data-game-id]");
      if (!row) return;
      ev.preventDefault();
      openGameModal(Number(row.dataset.gameId), row);
    });
  }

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
      if (!hasMissingVisibleChunk()) {
        ensureVisibleChunksLoaded(true);
      } else {
        window.clearTimeout(state.catalogScrollDebounce);
        state.catalogScrollDebounce = window.setTimeout(() => {
          ensureVisibleChunksLoaded(true);
        }, VS_SCROLL_DEBOUNCE_MS);
      }
    }, { passive: true });

    const onResize = () => {
      syncHeaderScrollbarGutter();
      if (state.activeTab === "catalog" && state.catalogInitialized) {
        renderVirtualWindow();
        ensureVisibleChunksLoaded(true);
      }
    };
    if (typeof window.ResizeObserver === "function") {
      new window.ResizeObserver(onResize).observe(vp);
    } else {
      window.addEventListener("resize", onResize);
    }
    syncHeaderScrollbarGutter();
  }
}
