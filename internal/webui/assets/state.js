export const SESSION_KEY = "retrocache_admin_api_key";
export const VS_ROW_HEIGHT = 44;
export const VS_MAX_SCROLL_HEIGHT = 5000000;
export const VS_CHUNK_SIZE = 200;
export const VS_OVERSCAN = 8;
export const VS_PREFETCH_RADIUS = 2;
export const VS_MAX_CACHED_CHUNKS = 60;
export const VS_SCROLL_DEBOUNCE_MS = 90;

export const ALPHA_LETTERS = [
  "#", "A", "B", "C", "D", "E", "F", "G", "H", "I", "J", "K", "L", "M",
  "N", "O", "P", "Q", "R", "S", "T", "U", "V", "W", "X", "Y", "Z",
];

// [fullLabel, shortLabel]
export const SOURCE_LABELS = {
  launchbox: ["LaunchBox", "LaunchBox"],
  libretro: ["Libretro / No-Intro DATs", "Libretro"],
  esde: ["ES-DE / Skyscraper", "ES-DE"],
  screenscraper: ["ScreenScraper", "ScreenScraper"],
  igdb: ["IGDB", "IGDB"],
  steamgriddb: ["SteamGridDB", "SteamGridDB"],
  hasheous: ["Hasheous", "Hasheous"],
};

export const RELEASE_TYPE_META = {
  official: ["Official", "badge-ok"],
  rom_hack: ["ROM Hack", "badge-warn"],
  homebrew: ["Homebrew", "badge-accent"],
  unlicensed: ["Unlicensed", "badge-danger"],
  prototype: ["Prototype", "badge-warn"],
  demo: ["Demo", "badge-muted"],
  bios: ["BIOS", "badge-muted"],
};

export const hasOwn = Object.prototype.hasOwnProperty;

export const state = {
  activeTab: "overview",
  systems: [],
  systemsAlpha: [],
  systemBySlug: new Map(),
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
  overviewAbort: null,
  modalAbort: null,
  modalReqSeq: 0,
  adminKey: sessionStorage.getItem(SESSION_KEY) || "",
  adminUnlocked: false,
  adminVerifyInFlight: false,
  prewarmStatusInFlight: false,
  prewarmActionInFlight: false,
  lastFocusedEl: null,
  lastFocusedGameId: null,
  prewarmTimer: null,
};

export function formatSourceLabel(raw, short = false) {
  if (!raw) return "—";
  const key = String(raw).trim().toLowerCase();
  return hasOwn.call(SOURCE_LABELS, key) ? SOURCE_LABELS[key][short ? 1 : 0] : String(raw);
}

export function formatReleaseType(raw) {
  if (!raw) return "Unclassified";
  const key = String(raw).trim().toLowerCase();
  return hasOwn.call(RELEASE_TYPE_META, key) ? RELEASE_TYPE_META[key][0] : String(raw);
}

export function formatSystemName(slug) {
  if (!slug) return "—";
  const key = String(slug).trim().toLowerCase();
  const sys = state.systemBySlug.get(key);
  if (!sys || !sys.display_name || sys.display_name.toLowerCase() === key) {
    return String(slug);
  }
  return `${sys.display_name} (${sys.slug})`;
}

export function letterForTitle(title) {
  if (!title) return "";
  let s = String(title);
  if (/^the\s+\S/i.test(s)) {
    s = s.replace(/^the\s+/i, "");
  }
  const ch = s.charAt(0);
  if (/^[A-Za-z]/.test(ch)) return ch.toUpperCase();
  return ch.charCodeAt(0) < 0x61 ? "#" : "";
}
