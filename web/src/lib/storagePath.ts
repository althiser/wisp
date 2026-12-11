// "Use storage folder" in the environment form: the same rules as the
// server's deploy.IsPathSetting and deploy.StoragePathFor (internal/deploy/storage.go).

const PATH_SUFFIXES = ["_DIRECTORY", "_FOLDER", "_DIR", "_PATH", "_FILE"];
const FOLDER_SUFFIXES = ["_DIRECTORY", "_FOLDER", "_DIR"];
/** Where a file sat on Linux, not what it is: dropped from the front (/data/assets -> assets). */
const GENERIC = new Set(["data", "var", "app", "tmp", "home", "mnt", "srv", "opt", "usr", "lib", "run", "storage"]);
const DRIVE = /^[A-Za-z]:[\\/]/;
/** Names a browser build reads: never a file on this PC. */
const BROWSER_PREFIXES = ["NEXT_PUBLIC_", "VITE_", "PUBLIC_", "REACT_APP_"];

const trimQuotes = (s: string) => {
  const t = s.trim();
  return t.length >= 2 && (t[0] === '"' || t[0] === "'") && t[t.length - 1] === t[0] ? t.slice(1, -1) : t;
};

const suffixOf = (name: string, suffixes: string[]) => {
  const u = name.toUpperCase();
  return suffixes.find((s) => u.endsWith(s) && u.length > s.length) ?? "";
};

const hasExtension = (seg: string) => {
  const i = seg.lastIndexOf(".");
  return i > 0 && i < seg.length - 1;
};

/** The example is a file-system path: starts with /, ./, ../ or a drive letter, and is not a URL. */
export function looksLikePath(example: string): boolean {
  const e = trimQuotes(example);
  if (!e || e.includes("://") || e.startsWith("//")) return false;
  return e.startsWith("/") || e.startsWith("./") || e.startsWith("../") || e.startsWith(".\\") || e.startsWith("..\\") || DRIVE.test(e);
}

/** The setting is a file-system location, by its name (…_DIR, _DIRECTORY, _PATH, _FILE, _FOLDER) or its example. */
export function isPathSetting(name: string, example: string): boolean {
  if (BROWSER_PREFIXES.some((p) => name.toUpperCase().startsWith(p))) return false;
  if (trimQuotes(example).includes("://")) return false;
  return suffixOf(name, PATH_SUFFIXES) !== "" || looksLikePath(example);
}

function segments(p: string): string[] {
  let s = trimQuotes(p);
  if (DRIVE.test(s)) s = s.slice(2);
  return s
    .split(/[\\/]+/)
    .map((x) => x.replace(/^\.+/, ""))
    .filter(Boolean);
}

/**
 * A path inside the storage folder for the setting, from the example's last segments:
 * /secrets/app-secrets.json -> <storage>\secrets\app-secrets.json, /data/assets -> <storage>\assets,
 * ./.assets -> <storage>\assets; no example -> <storage>\<name lowercased without its suffix>.
 */
export function storagePathFor(storage: string, name: string, example: string): string {
  let segs = segments(example);
  if (looksLikePath(example) && segs.length > 0) {
    const keep = suffixOf(name, FOLDER_SUFFIXES) === "" && hasExtension(segs[segs.length - 1]!) ? 2 : 1;
    if (segs.length > keep) segs = segs.slice(segs.length - keep);
    while (segs.length > 1 && GENERIC.has(segs[0]!.toLowerCase())) segs = segs.slice(1);
    return `${storage}\\${segs.join("\\")}`;
  }
  const suffix = suffixOf(name, PATH_SUFFIXES);
  const base = (suffix ? name.slice(0, name.length - suffix.length) : name).toLowerCase() || "files";
  return `${storage}\\${base}`;
}
