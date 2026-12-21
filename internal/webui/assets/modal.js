import { state, formatSourceLabel, formatReleaseType, formatSystemName } from "./state.js";
import { $, el, fmtBytes, renderKvList, safeCacheOnlyMediaURL } from "./dom.js";
import { apiFetch } from "./api.js";

const FOCUSABLE_SELECTOR = 'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), video[controls], [tabindex]:not([tabindex="-1"])';

function setBackgroundInert(inert) {
  for (const node of document.querySelectorAll("body > header, body > main")) {
    node.inert = inert;
  }
}

export async function openGameModal(gameId, triggerEl) {
  if (state.modalAbort) state.modalAbort.abort();
  const ctrl = new AbortController();
  state.modalAbort = ctrl;
  const seq = ++state.modalReqSeq;

  state.lastFocusedEl = triggerEl || document.activeElement;
  state.lastFocusedGameId = gameId;

  const modal = $("game-modal");
  const body = $("modal-body");
  $("modal-title").textContent = "Loading...";
  $("modal-subtitle").textContent = "";
  body.replaceChildren(el("div", "muted", "Fetching game details..."));
  modal.classList.remove("hidden");
  setBackgroundInert(true);
  $("modal-close").focus();

  try {
    const { resp, data } = await apiFetch(`/v1/games/${encodeURIComponent(String(gameId))}`, { signal: ctrl.signal });
    if (seq !== state.modalReqSeq || modal.classList.contains("hidden")) return;
    if (!resp.ok || !data) {
      body.replaceChildren(el("div", "alert alert-error", `Failed to load game #${gameId} (HTTP ${resp.status})`));
      return;
    }
    renderGameModal(data);
  } catch (e) {
    if (e.name === "AbortError" || seq !== state.modalReqSeq || modal.classList.contains("hidden")) return;
    body.replaceChildren(el("div", "alert alert-error", `Error loading game: ${e.message}`));
  } finally {
    if (state.modalAbort === ctrl) state.modalAbort = null;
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

  const nodes = [];
  if (g.description) {
    nodes.push(el("p", "detail-desc", g.description));
  }

  nodes.push(renderKvList([
    ["Canonical ID", String(g.id)],
    ["System", systemDisplay],
    ["Release Type", formatReleaseType(g.release_type)],
    ["Age Ratings", Array.isArray(g.age_ratings) && g.age_ratings.length ? g.age_ratings.join(", ") : "—"],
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
  ]));

  if (g.field_sources && Object.keys(g.field_sources).length > 0) {
    nodes.push(
      el("div", "kpi-label", "Field Provenance"),
      el("div", "badge-row", ...Object.keys(g.field_sources).sort().map((field) =>
        el("span", "badge badge-muted", `${field}: ${formatSourceLabel(g.field_sources[field], true)}`),
      )),
    );
  }

  // Cached Media Gallery (strictly fetch=false via URLSearchParams)
  const media = Array.isArray(g.media) ? g.media : [];
  nodes.push(el("div", "kpi-label", `Cached Media (${media.length})`));
  if (media.length === 0) {
    nodes.push(el("div", "muted", "No media blobs cached for this game yet."));
  } else {
    const seenUrls = new Set();
    const cards = [];
    for (const m of media) {
      const safeUrl = safeCacheOnlyMediaURL(m.url);
      if (!safeUrl || seenUrls.has(safeUrl)) continue;
      seenUrls.add(safeUrl);

      const ct = (m.content_type || "").toLowerCase();
      let preview;
      if (m.category === "video" || ct.startsWith("video/")) {
        preview = el("video", { controls: true, preload: "metadata", src: safeUrl });
      } else if (m.category === "manual" || ct === "application/pdf") {
        preview = el("div", "media-link-box",
          el("a", { className: "btn btn-primary", href: safeUrl, target: "_blank", rel: "noopener noreferrer" }, "Open Cached Manual"),
        );
      } else {
        preview = el("img", { loading: "lazy", alt: `${g.canonical_title} ${m.media_type}`, src: safeUrl });
      }

      const label = m.esde_alias ? `${m.media_type} (${m.esde_alias})` : m.media_type;
      cards.push(el("div", "media-card",
        preview,
        el("div", "media-caption",
          el("span", "", m.region ? `${label} · ${m.region}` : label),
          el("span", "", fmtBytes(m.size_bytes || 0)),
        ),
      ));
    }
    nodes.push(el("div", "media-grid", ...cards));
  }

  $("modal-body").replaceChildren(...nodes);
}

export function closeGameModal() {
  const modal = $("game-modal");
  if (!modal || modal.classList.contains("hidden")) return;

  if (state.modalAbort) {
    state.modalAbort.abort();
    state.modalAbort = null;
  }
  state.modalReqSeq += 1;

  // Pause and unload any playing video elements so audio stops immediately.
  for (const v of modal.querySelectorAll("video")) {
    v.pause();
    v.removeAttribute("src");
    v.load();
  }
  $("modal-body").replaceChildren();
  modal.classList.add("hidden");
  setBackgroundInert(false);

  let target = null;
  if (state.lastFocusedEl && state.lastFocusedEl.isConnected) {
    target = state.lastFocusedEl;
  } else if (state.lastFocusedGameId != null) {
    const win = $("catalog-window");
    const escaped = typeof CSS !== "undefined" && typeof CSS.escape === "function"
      ? CSS.escape(String(state.lastFocusedGameId))
      : String(state.lastFocusedGameId).replace(/[^0-9A-Za-z_-]/g, "");
    if (win) target = win.querySelector(`[data-game-id="${escaped}"]`);
  }
  if (!target) target = $("catalog-viewport");
  if (target && typeof target.focus === "function") {
    target.focus({ preventScroll: true });
  }
}

export function initModalEvents() {
  const modal = $("game-modal");
  $("modal-close").addEventListener("click", closeGameModal);
  modal.addEventListener("click", (ev) => {
    if (ev.target === modal) closeGameModal();
  });
  document.addEventListener("keydown", (ev) => {
    if (modal.classList.contains("hidden")) return;
    if (ev.key === "Escape") {
      ev.preventDefault();
      closeGameModal();
      return;
    }
    if (ev.key === "Tab") {
      const focusables = Array.from(modal.querySelectorAll(FOCUSABLE_SELECTOR))
        .filter((node) => node.offsetParent !== null);
      if (focusables.length === 0) return;
      const first = focusables[0];
      const last = focusables[focusables.length - 1];
      if (ev.shiftKey && (document.activeElement === first || !modal.contains(document.activeElement))) {
        ev.preventDefault();
        last.focus();
      } else if (!ev.shiftKey && (document.activeElement === last || !modal.contains(document.activeElement))) {
        ev.preventDefault();
        first.focus();
      }
    }
  });
}
