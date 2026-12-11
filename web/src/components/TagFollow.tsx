import { useEffect, useState } from "react";
import { api, errorMessage } from "../api/client";
import type { GitHubTag } from "../api/types";
import { timeAgo } from "../lib/format";
import { Field, Input, Spinner, cx } from "./ui";

export type Follow = "branch" | "tags";

/**
 * "Follow: branch | tags matching <pattern>" for a GitHub source (docs/api.md
 * 12.4), with a live list of the matching tags, newest first.
 */
export function FollowChoice({
  repo,
  follow,
  branch,
  pattern,
  onChange,
  branchField,
  error,
}: {
  /** owner/repo, or null while the link is not a GitHub repo. */
  repo: string | null;
  follow: Follow;
  branch: string;
  pattern: string;
  onChange: (patch: { follow?: Follow; pattern?: string }) => void;
  /** The branch picker or input, shown while following the branch. */
  branchField: React.ReactNode;
  error?: string;
}) {
  const radio = (value: Follow, label: string) => (
    <label className="flex items-center gap-2 text-[14.5px]">
      <input
        type="radio"
        name="follow"
        className="accent-[var(--ns-accent)]"
        checked={follow === value}
        onChange={() => onChange({ follow: value, pattern: value === "tags" && !pattern ? "v*" : pattern })}
      />
      {label}
    </label>
  );
  return (
    <div className="flex flex-col gap-3">
      <fieldset className="flex flex-col gap-2">
        <legend className="mb-1 text-[14px] font-medium">Follow</legend>
        <div className="flex flex-wrap gap-x-6 gap-y-2">
          {radio("branch", branch ? `Branch ${branch}` : "A branch")}
          {radio("tags", "Tags matching a pattern")}
        </div>
      </fieldset>
      {follow === "branch" ? (
        branchField
      ) : (
        <>
          <Field label="Tag pattern" hint="* matches anything, such as v* or release-*. The newest matching tag deploys." error={error}>
            {(p) => <Input {...p} mono spellCheck={false} autoComplete="off" placeholder="v*" value={pattern} onChange={(e) => onChange({ pattern: e.target.value })} />}
          </Field>
          {repo && <TagPreview repo={repo} pattern={pattern.trim()} />}
        </>
      )}
    </div>
  );
}

/** The tags of repo matching pattern, newest first (debounced). */
export function TagPreview({ repo, pattern }: { repo: string; pattern: string }) {
  const [tags, setTags] = useState<GitHubTag[] | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  useEffect(() => {
    if (!pattern) {
      setTags(null);
      return;
    }
    const [owner = "", name = ""] = repo.split("/");
    let live = true;
    setLoading(true);
    const t = window.setTimeout(() => {
      api
        .githubTags(owner, name, pattern)
        .then((r) => {
          if (!live) return;
          setTags(r.tags);
          setErr(null);
        })
        .catch((e) => live && setErr(errorMessage(e)))
        .finally(() => live && setLoading(false));
    }, 350);
    return () => {
      live = false;
      window.clearTimeout(t);
    };
  }, [repo, pattern]);
  if (!pattern) return null;
  if (err) return <p className="text-[13px] text-bad">{err}</p>;
  if (!tags) return loading ? <Spinner className="text-muted" /> : null;
  if (!tags.length) return <p className="text-[13px] text-muted">No tag matches {pattern} yet. The first matching tag will deploy.</p>;
  return (
    <ul className={cx("flex flex-col gap-1 text-[13px]", loading && "opacity-60")} aria-label="Matching tags, newest first">
      {tags.slice(0, 6).map((t, i) => (
        <li key={t.name} className="flex items-baseline gap-2">
          <span className="font-mono">{t.name}</span>
          <span className="text-faint">{t.sha.slice(0, 7)}</span>
          <span className="text-muted">{timeAgo(t.committedAt)}</span>
          {i === 0 && <span className="text-ok">newest: deploys</span>}
        </li>
      ))}
      {tags.length > 6 && <li className="text-faint">and {tags.length - 6} more</li>}
    </ul>
  );
}

/** owner/repo of a GitHub link, or null. */
export function repoOf(url: string): string | null {
  const m = /github\.com\/([^/\s]+)\/([^/\s#?]+)/.exec(url);
  return m ? `${m[1]}/${(m[2] ?? "").replace(/\.git$/, "")}` : null;
}
