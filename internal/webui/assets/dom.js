import { RELEASE_TYPE_META, hasOwn } from "./state.js";

export function $(id) {
  return document.getElementById(id);
}

// Create a DOM element safely (zero HTML parsing) with optional className or props object + children.
export function el(tag, props, ...children) {
  const node = document.createElement(tag);
  if (typeof props === "string") {
    if (props) node.className = props;
  } else if (props && typeof props === "object") {
    for (const [k, v] of Object.entries(props)) {
      if (v === undefined || v === null || v === false) continue;
      if (k === "className") {
        node.className = v;
      } else if (k === "dataset") {
        Object.assign(node.dataset, v);
      } else if (k === "attrs") {
        for (const [ak, av] of Object.entries(v)) {
          if (av !== undefined && av !== null) node.setAttribute(ak, String(av));
        }
      } else {
        node[k] = v;
      }
    }
  }
  for (const child of children) {
    if (child === undefined || child === null || child === false) continue;
    node.appendChild(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return node;
}

export function fmtInt(n) {
  return typeof n === "number" && Number.isFinite(n) ? n.toLocaleString() : "0";
}

export function fmtBytes(bytes) {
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

export function fmtUnix(ts) {
  return ts ? new Date(ts * 1000).toLocaleString() : "—";
}

export function showAlert(node, msg, kind) {
  if (!node) return;
  if (!msg) {
    node.classList.add("hidden");
    node.textContent = "";
    return;
  }
  node.className = `alert ${kind === "ok" ? "alert-ok" : "alert-error"}`;
  node.textContent = msg;
}

export function renderKvList(rows, target) {
  const list = target || el("div", "kv-list");
  const nodes = rows.map(([k, v, valCls]) =>
    el("div", "kv-row",
      el("span", "kv-key", k),
      el("span", valCls ? `kv-val ${valCls}` : "kv-val", v),
    ),
  );
  list.replaceChildren(...nodes);
  return list;
}

export function renderProgressBar(pct, tone) {
  const fill = el("div", tone ? `progress-fill ${tone}` : "progress-fill");
  fill.style.width = `${pct}%`;
  return el("div", "progress-track", fill);
}

export function releaseTypeBadge(rt) {
  if (!rt) return null;
  const key = String(rt).trim().toLowerCase();
  const [label, cls] = hasOwn.call(RELEASE_TYPE_META, key)
    ? RELEASE_TYPE_META[key]
    : [String(rt), "badge-muted"];
  return el("span", `badge ${cls}`, label);
}

export function safeCacheOnlyMediaURL(rawUrl) {
  if (typeof rawUrl !== "string" || !rawUrl.startsWith("/v1/")) {
    return null;
  }
  try {
    const u = new URL(rawUrl, window.location.origin);
    if (u.origin !== window.location.origin || !u.pathname.startsWith("/v1/")) {
      return null;
    }
    u.searchParams.set("fetch", "false");
    return u.pathname + u.search;
  } catch {
    return null;
  }
}
