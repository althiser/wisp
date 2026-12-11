import type { Inspection, SiteType, Source, SourceInput } from "../api/types";

export const typeLabel: Record<SiteType, string> = {
  nextjs: "Next.js",
  node: "Node app",
  static: "Static site",
};

/** Turns whatever the user typed into a source, or says why it can't. */
export function parseSource(raw: string): { source: SourceInput } | { error: string } | null {
  const text = raw.trim().replace(/^"(.*)"$/, "$1"); // Explorer's "Copy as path" adds quotes
  if (!text) return null;
  if (/^(https?:\/\/)?(www\.)?github\.com\//i.test(text)) {
    const url = text.startsWith("http") ? text : `https://${text}`;
    const m = /^https?:\/\/(?:www\.)?github\.com\/([^/\s]+)\/([^/\s#?]+?)(?:\.git)?(?:\/tree\/([^\s#?]+))?\/?$/i.exec(url);
    if (!m) return { error: "Use a link to the repo itself, like https://github.com/you/site." };
    return { source: { kind: "github", url: `https://github.com/${m[1]}/${m[2]}`, branch: m[3] ? decodeURIComponent(m[3]) : null } };
  }
  if (/^(?:proxy:)?(?:https?:\/\/)?(?:(?:localhost|127\.0\.0\.1|\[::1\]):)?\d{2,5}(?:\/.*)?$/i.test(text)) {
    return { source: { kind: "folder", path: text } };
  }
  if (/^https?:\/\//i.test(text) || /^git@/i.test(text)) {
    return { error: "Only GitHub links work for now. You can also use a folder on this PC or a local dev port like 127.0.0.1:5173." };
  }
  if (/^[a-z]:\\/i.test(text) || /^\\\\[^\\]+\\[^\\]+/.test(text) || /^[a-z]:\//i.test(text)) {
    return { source: { kind: "folder", path: text.replace(/\//g, "\\").replace(/\\+$/, "") || text } };
  }
  return { error: "Enter a folder like C:\\Sites\\blog, a GitHub link, or a local dev port like 127.0.0.1:5173." };
}

export function sourceText(s: Source | SourceInput): string {
  return s.kind === "folder" ? s.path : s.url;
}

/**
 * Whether "Serve live from this folder" can apply: a static site from a real
 * folder on this PC (not a local dev port) with no build command. The
 * server checks the same and that the folder can be read.
 */
export function canServeLive(type: SiteType | null | undefined, source: Source | SourceInput | null | undefined, buildCommand: string | null | undefined): boolean {
  if (type !== "static" || !source || source.kind !== "folder") return false;
  const path = source.path.trim();
  if (!/^[a-z]:[\\/]/i.test(path) && !/^\\\\[^\\]+\\[^\\]+/.test(path)) return false;
  if (/[\\/]\.managed-proxy[\\/]?$/i.test(path)) return false; // a local dev port forward
  return !(buildCommand ?? "").trim();
}

/** Folder or repo name, as a starting point for the site name. */
export function nameFromSource(s: SourceInput): string {
  if (s.kind === "folder" && /^(?:proxy:)?(?:https?:\/\/)?(?:(?:localhost|127\.0\.0\.1|\[::1\]):)?(\d{2,5})/i.test(s.path)) {
    const m = /(\d{2,5})/.exec(s.path);
    return m ? `dev-${m[1]}` : "dev-proxy";
  }
  const last = s.kind === "folder" ? s.path.split("\\").filter(Boolean).pop() : s.url.split("/").pop();
  return slugify(last ?? "");
}

/** Keeps the name field to what the backend accepts, as the user types. */
export function slugify(v: string): string {
  return v
    .toLowerCase()
    .replace(/[\s_.]+/g, "-")
    .replace(/[^a-z0-9-]/g, "")
    .replace(/-{2,}/g, "-")
    .replace(/^[-0-9]+/, "")
    .slice(0, 40);
}

export function nameError(name: string, taken: string[]): string | null {
  if (!name) return "Give the site a name.";
  if (!/^[a-z]([a-z0-9-]*[a-z0-9])?$/.test(name)) return "End the name with a letter or number.";
  if (taken.includes(name)) return "Another site already has this name.";
  return null;
}

/** "https://Shop.Example.com/" → "shop.example.com". Several may be separated by commas or spaces. */
export function parseDomains(raw: string): { domains: string[]; error: string | null } {
  const domains = raw
    .split(/[,;]+/)
    .map((d) => d.trim().toLowerCase().replace(/^https?:\/\//, "").replace(/\/.*$/, ""))
    .filter(Boolean);
  for (const d of domains) {
    if (d === "localhost" || d.endsWith(".localhost")) return { domains, error: "Leave out .localhost addresses; the site gets one already." };
    if (!/^(?=.{1,253}$)([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$/.test(d)) return { domains, error: `“${d}” isn't a domain. Use something like shop.example.com.` };
  }
  return { domains: [...new Set(domains)], error: null };
}

export function describeInspection(i: Inspection): string {
  const parts: string[] = [];
  // Not checked in time (a large repo): only where the code comes from.
  if (!i.type && !i.problems.some((p) => p.blocking)) {
    return i.source.kind === "github" ? `Found the repo · ${i.source.branch} branch` : "Found the folder";
  }
  if (i.type) parts.push(typeLabel[i.type]);
  if (i.packageManager) parts.push(i.packageManager);
  if (i.packageManager && i.nodeVersion) parts.push(`Node ${i.nodeVersion}`);
  if (i.source.kind === "github") parts.push(`${i.source.branch} branch`);
  return parts.join(" · ");
}

export function localAddress(name: string, proxyPort: number | undefined): string {
  return `${name || "name"}.localhost${proxyPort && proxyPort !== 80 ? `:${proxyPort}` : ""}`;
}
