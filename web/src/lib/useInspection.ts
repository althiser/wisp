import { useCallback, useEffect, useRef, useState } from "react";
import { api, ApiError, errorMessage } from "../api/client";
import type { Inspection, SourceInput } from "../api/types";
import { parseSource } from "./source";

export type InspectState =
  | { status: "empty" }
  | { status: "invalid"; error: string }
  | { status: "checking"; source: SourceInput }
  | { status: "done"; source: SourceInput; inspection: Inspection }
  | { status: "failed"; source: SourceInput; error: string };

/**
 * Inspects the source a moment after the user stops typing. `now()` skips
 * the wait (used on blur and on submit) and resolves with the result.
 */
export function useInspection(raw: string, branch: string, rootDir: string, delay = 650) {
  const [state, setState] = useState<InspectState>({ status: "empty" });
  const seq = useRef(0);
  const pending = useRef<Promise<InspectState> | null>(null);
  const lastKey = useRef("");

  const run = useCallback((): Promise<InspectState> => {
    const parsed = parseSource(raw);
    if (!parsed) {
      const s: InspectState = { status: "empty" };
      setState(s);
      lastKey.current = "";
      return Promise.resolve(s);
    }
    if ("error" in parsed) {
      const s: InspectState = { status: "invalid", error: parsed.error };
      setState(s);
      lastKey.current = "";
      return Promise.resolve(s);
    }
    let source = parsed.source;
    if (source.kind === "github" && branch.trim()) source = { ...source, branch: branch.trim() };
    const key = JSON.stringify([source, rootDir.trim()]);
    if (key === lastKey.current && pending.current) return pending.current;
    lastKey.current = key;

    const id = ++seq.current;
    setState({ status: "checking", source });
    const p = api.inspect(source, rootDir.trim() || null).then(
      (inspection): InspectState => ({ status: "done", source, inspection }),
      (e: unknown): InspectState => {
        const msg = e instanceof ApiError && e.fields ? Object.values(e.fields)[0] ?? e.message : errorMessage(e);
        return { status: "failed", source, error: msg };
      },
    );
    pending.current = p;
    void p.then((s) => {
      if (id === seq.current) setState(s);
    });
    return p;
  }, [raw, branch, rootDir]);

  useEffect(() => {
    const parsed = parseSource(raw);
    if (!parsed || "error" in parsed) {
      // Don't nag while typing; the error shows on blur or submit.
      seq.current++;
      lastKey.current = "";
      pending.current = null;
      setState({ status: "empty" });
      return;
    }
    const t = window.setTimeout(() => void run(), delay);
    return () => window.clearTimeout(t);
  }, [raw, branch, rootDir, delay, run]);

  return { state, now: run };
}
