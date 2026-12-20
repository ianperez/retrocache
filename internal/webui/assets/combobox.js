import { state, formatSystemName } from "./state.js";
import { $, el, fmtInt } from "./dom.js";

export function openSystemCombobox(filtering) {
  const input = $("catalog-system-input");
  const list = $("catalog-system-listbox");
  if (!input || !list) return;
  state.comboOpen = true;
  state.comboFiltering = !!filtering;
  input.setAttribute("aria-expanded", "true");
  list.classList.remove("hidden");
  renderSystemComboboxList();
}

export function closeSystemCombobox(revertInput) {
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

export function renderSystemComboboxList() {
  const input = $("catalog-system-input");
  const list = $("catalog-system-listbox");
  if (!input || !list) return;

  const q = state.comboFiltering ? (input.value || "").trim().toLowerCase() : "";
  const items = [];
  if (!q || "all systems".includes(q)) {
    items.push({ slug: "", display_name: "All Systems", game_count: null });
  }
  for (const sys of state.systemsAlpha) {
    if (!q || sys.display_name.toLowerCase().includes(q) || sys.slug.toLowerCase().includes(q)) {
      items.push(sys);
    }
  }
  state.comboItems = items;

  if (items.length === 0) {
    state.comboActiveIndex = -1;
    input.removeAttribute("aria-activedescendant");
    list.replaceChildren(el("li", "combobox-empty", "No matching systems"));
    return;
  }

  if (state.comboActiveIndex < 0 || state.comboActiveIndex >= items.length) {
    const selectedIdx = items.findIndex((it) => it.slug === state.catalogSystem);
    state.comboActiveIndex = selectedIdx >= 0 ? selectedIdx : 0;
  }

  const nodes = items.map((item, idx) => {
    const meta = item.slug
      ? el("span", "combobox-option-meta", `${item.slug}${item.game_count != null ? ` · ${fmtInt(item.game_count)}` : ""}`)
      : null;
    return el("li", {
      id: `sys-opt-${idx}`,
      className: "combobox-option",
      dataset: { idx: String(idx), slug: item.slug },
      attrs: { role: "option", "aria-selected": item.slug === state.catalogSystem ? "true" : "false" },
    },
      el("span", "combobox-option-name", item.display_name),
      meta,
    );
  });

  list.replaceChildren(...nodes);
  setComboActiveIndex(state.comboActiveIndex, false);
}

export function setComboActiveIndex(idx, scrollIntoView) {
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

export function initComboboxEvents(onSelect) {
  const sysWrap = $("catalog-system-wrap");
  const sysInput = $("catalog-system-input");
  const sysClear = $("catalog-system-clear");
  const sysList = $("catalog-system-listbox");

  if (sysList) {
    sysList.addEventListener("mousedown", (ev) => {
      const opt = ev.target.closest(".combobox-option");
      if (!opt) return;
      ev.preventDefault();
      onSelect(opt.dataset.slug || "");
    });
    sysList.addEventListener("mouseover", (ev) => {
      const opt = ev.target.closest(".combobox-option");
      if (!opt || opt.dataset.idx == null) return;
      const idx = Number(opt.dataset.idx);
      if (Number.isInteger(idx) && idx !== state.comboActiveIndex) {
        setComboActiveIndex(idx, false);
      }
    });
  }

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
        if (!state.comboOpen) openSystemCombobox(false);
        else setComboActiveIndex(state.comboActiveIndex + 1, true);
      } else if (ev.key === "ArrowUp") {
        ev.preventDefault();
        if (!state.comboOpen) openSystemCombobox(false);
        else setComboActiveIndex(state.comboActiveIndex - 1, true);
      } else if (ev.key === "Enter") {
        if (state.comboOpen && state.comboItems.length > 0) {
          ev.preventDefault();
          const pick = state.comboItems[Math.max(0, state.comboActiveIndex)];
          if (pick) onSelect(pick.slug);
        }
      } else if (ev.key === "Escape" && state.comboOpen) {
        ev.preventDefault();
        ev.stopPropagation();
        closeSystemCombobox(true);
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
    sysClear.addEventListener("click", () => onSelect(""));
  }
}
