import { state } from "./state.js";
import { $ } from "./dom.js";
import { loadHealthAndStats, setOverviewHooks } from "./overview.js";
import { loadSystems, renderSystemsTable, initSystemsEvents } from "./systems.js";
import {
  initAlphaBar,
  syncCatalogFilterControls,
  resetCatalogFilters,
  syncHeaderScrollbarGutter,
  resetCatalog,
  renderVirtualWindow,
  ensureVisibleChunksLoaded,
  initCatalogEvents,
} from "./catalog.js";
import { initModalEvents } from "./modal.js";
import { verifyAdminKey, loadAdminPrewarmStatus, syncPrewarmUI, initAdminEvents } from "./admin.js";

function switchTab(tabName, { forceCatalogReset = false, focusTab = false } = {}) {
  if (state.activeTab === "catalog" && tabName !== "catalog") {
    const vp = $("catalog-viewport");
    if (vp) state.lastCatalogScrollTop = vp.scrollTop;
  }
  state.activeTab = tabName;

  for (const btn of document.querySelectorAll(".tab")) {
    const isCurrent = btn.dataset.tab === tabName;
    btn.classList.toggle("active", isCurrent);
    btn.setAttribute("aria-selected", isCurrent ? "true" : "false");
    btn.tabIndex = isCurrent ? 0 : -1;
    if (isCurrent && focusTab) btn.focus();
  }
  for (const panel of document.querySelectorAll(".tab-panel")) {
    panel.classList.toggle("hidden", panel.id !== `tab-${tabName}`);
  }

  if (tabName === "catalog") {
    syncHeaderScrollbarGutter();
    if (forceCatalogReset || (!state.catalogInitialized && state.catalogInFlight.size === 0)) {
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

function initTabNavigation() {
  const tablist = document.querySelector(".tabs");
  const tabs = Array.from(document.querySelectorAll(".tab"));

  for (const btn of tabs) {
    btn.addEventListener("click", () => switchTab(btn.dataset.tab));
  }

  if (tablist) {
    tablist.addEventListener("keydown", (ev) => {
      const idx = tabs.indexOf(document.activeElement);
      if (idx === -1) return;
      let nextIdx = -1;
      if (ev.key === "ArrowRight") nextIdx = (idx + 1) % tabs.length;
      else if (ev.key === "ArrowLeft") nextIdx = (idx - 1 + tabs.length) % tabs.length;
      else if (ev.key === "Home") nextIdx = 0;
      else if (ev.key === "End") nextIdx = tabs.length - 1;
      if (nextIdx >= 0) {
        ev.preventDefault();
        switchTab(tabs[nextIdx].dataset.tab, { focusTab: true });
      }
    });
  }
}

function boot() {
  setOverviewHooks({ onPrewarmSync: syncPrewarmUI });
  initAlphaBar();
  initTabNavigation();
  initCatalogEvents();
  initModalEvents();
  initAdminEvents();
  initSystemsEvents((slug) => {
    resetCatalogFilters({ system: slug });
    switchTab("catalog", { forceCatalogReset: true });
  });

  $("health-pill").addEventListener("click", loadHealthAndStats);
  $("refresh-btn").addEventListener("click", () => {
    loadHealthAndStats();
    loadSystems();
    if (state.activeTab === "catalog") resetCatalog();
  });

  syncCatalogFilterControls();
  loadHealthAndStats();
  loadSystems();
  if (state.adminKey) verifyAdminKey(state.adminKey, true);

  window.setInterval(() => {
    if (document.visibilityState === "visible" && state.activeTab === "overview") {
      loadHealthAndStats();
    }
  }, 15000);
}

document.addEventListener("DOMContentLoaded", boot);
