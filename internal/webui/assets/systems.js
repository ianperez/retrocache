import { state } from "./state.js";
import { $, el, fmtInt } from "./dom.js";
import { apiFetch, extractApiError } from "./api.js";
import { renderSystemComboboxList } from "./combobox.js";
import { syncCatalogFilterControls } from "./catalog.js";

function setSystemsError(msg) {
  const errBox = $("systems-error");
  if (!errBox) return;
  if (!msg) {
    errBox.replaceChildren();
    errBox.classList.add("hidden");
    return;
  }
  errBox.classList.remove("hidden");
  const retryBtn = el("button", { type: "button", className: "btn btn-ghost btn-sm" }, "Retry");
  retryBtn.addEventListener("click", () => loadSystems());
  errBox.replaceChildren(el("span", "", msg), retryBtn);
}

export async function loadSystems() {
  try {
    const { resp, data } = await apiFetch("/v1/systems");
    if (!resp.ok || !data || !Array.isArray(data.systems)) {
      setSystemsError(`Failed to load systems: ${extractApiError(resp, data)}`);
      return;
    }
    setSystemsError("");
    state.systems = data.systems.slice().sort((a, b) => (b.game_count - a.game_count) || a.display_name.localeCompare(b.display_name));
    state.systemsAlpha = data.systems.slice().sort((a, b) => a.display_name.localeCompare(b.display_name) || a.slug.localeCompare(b.slug));
    state.systemBySlug = new Map();
    for (const sys of data.systems) {
      if (sys && sys.slug) state.systemBySlug.set(String(sys.slug).toLowerCase(), sys);
    }
    populateSystemSelect($("pw-system"));
    syncCatalogFilterControls();
    if (state.comboOpen) renderSystemComboboxList();
    renderSystemsTable();
  } catch (e) {
    setSystemsError(`Failed to load systems: ${e.message}`);
  }
}

function populateSystemSelect(selectEl) {
  if (!selectEl) return;
  const prev = selectEl.value;
  selectEl.replaceChildren(
    el("option", { value: "" }, "All Systems"),
    ...state.systemsAlpha.map((sys) =>
      el("option", { value: sys.slug }, `${sys.display_name} (${sys.slug})`),
    ),
  );
  selectEl.value = prev;
}

export function renderSystemsTable() {
  const tbody = $("systems-tbody");
  const q = ($("systems-filter").value || "").trim().toLowerCase();
  const popOnly = $("systems-populated-only").checked;

  const filtered = state.systems.filter((s) => {
    if (popOnly && !s.game_count) return false;
    if (q && !s.display_name.toLowerCase().includes(q) && !s.slug.toLowerCase().includes(q)) return false;
    return true;
  });

  if (filtered.length === 0) {
    tbody.replaceChildren(el("tr", "", el("td", { className: "muted", colSpan: 6 }, "No matching systems.")));
    return;
  }

  tbody.replaceChildren(...filtered.map((sys) =>
    el("tr", "",
      el("td", "", sys.display_name),
      el("td", "", el("code", "", sys.slug)),
      el("td", "num", fmtInt(sys.game_count || 0)),
      el("td", "num", sys.screenscraper_id != null ? String(sys.screenscraper_id) : "—"),
      el("td", "num", sys.igdb_platform_id != null ? String(sys.igdb_platform_id) : "—"),
      el("td", "",
        el("button", { type: "button", className: "btn btn-ghost", dataset: { systemSlug: sys.slug } }, "Browse"),
      ),
    ),
  ));
}

export function initSystemsEvents(onBrowseSystem) {
  $("systems-filter").addEventListener("input", renderSystemsTable);
  $("systems-populated-only").addEventListener("change", renderSystemsTable);
  $("systems-tbody").addEventListener("click", (ev) => {
    const btn = ev.target.closest("button[data-system-slug]");
    if (btn) onBrowseSystem(btn.dataset.systemSlug);
  });
}
