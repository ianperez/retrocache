import { state } from "./state.js";

export async function apiFetch(path, opts) {
  const resp = await fetch(path, opts);
  const ct = resp.headers.get("content-type") || "";
  let data = null;
  if (ct.includes("application/json")) {
    data = await resp.json().catch(() => null);
  }
  return { resp, data };
}

export function extractApiError(resp, data) {
  return (data && data.error && data.error.message) || `HTTP ${resp.status}`;
}

export async function adminFetch(path, opts = {}, onUnauthorized) {
  const headers = Object.assign({ "X-API-Key": state.adminKey }, opts.headers || {});
  const res = await apiFetch(path, Object.assign({}, opts, { headers }));
  if (res.resp.status === 401 || res.resp.status === 403) {
    if (typeof onUnauthorized === "function") onUnauthorized(res.resp.status);
    return { ...res, unauthorized: true };
  }
  return { ...res, unauthorized: false };
}
