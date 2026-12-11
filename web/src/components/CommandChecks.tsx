import { useEffect, useState } from "react";
import { TriangleAlert } from "lucide-react";
import { api } from "../api/client";
import type { CommandCheck } from "../api/types";
import { Button } from "./ui";

/** A folder in a sentence: "" is the top folder. */
export const folderName = (f: string): string => (f === "" || f === "." ? "the top folder" : f);

/**
 * Where the release command and background processes run, checked against
 * the current release (docs/api.md 5.1 commandChecks). While the form is
 * edited, the values are checked again (debounced) without saving.
 */
export function useCommandChecks(
  site: string,
  saved: CommandCheck[] | undefined,
  edited: { releaseCommand: string; releaseFolder: string; background: { name: string; folder: string; command: string }[] } | null,
): CommandCheck[] {
  const [checks, setChecks] = useState<CommandCheck[] | null>(null);
  const key = edited ? JSON.stringify(edited) : "";
  useEffect(() => {
    if (!edited) {
      setChecks(null);
      return;
    }
    let live = true;
    const t = window.setTimeout(() => {
      api
        .checkCommands(site, {
          releaseCommand: edited.releaseCommand.trim() || null,
          releaseFolder: edited.releaseFolder.trim() || null,
          backgroundProcesses: edited.background
            .filter((b) => b.name.trim() && b.command.trim())
            .map((b) => ({ name: b.name.trim(), folder: b.folder.trim() || null, command: b.command.trim() })),
        })
        .then((r) => live && setChecks(r.checks))
        .catch(() => live && setChecks(null));
    }, 400);
    return () => {
      live = false;
      window.clearTimeout(t);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [site, key]);
  return checks ?? saved ?? [];
}

/** One command's line: where it runs, or what is wrong with a fix button. */
export function CommandCheckLine({ check, onFix }: { check: CommandCheck | undefined; onFix?: (folder: string) => void }) {
  if (!check) return null;
  if (check.problem) {
    return (
      <div className="flex flex-col gap-2 rounded-control border border-line bg-subtle px-3 py-2 text-[13.5px] sm:flex-row sm:items-center sm:justify-between ns-fade-in" role="status">
        <p className="flex gap-2">
          <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0 text-bad" />
          <span>{check.problem}</span>
        </p>
        {check.fixFolder !== null && onFix && (
          <Button size="sm" onClick={() => onFix(check.fixFolder ?? "")}>
            Run it in {folderName(check.fixFolder)}
          </Button>
        )}
      </div>
    );
  }
  if (check.note) return <p className="text-[13px] text-muted ns-fade-in">{check.note}</p>;
  return null;
}
