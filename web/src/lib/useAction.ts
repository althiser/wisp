import { useCallback, useState } from "react";
import { errorMessage } from "../api/client";

/**
 * Runs one user action at a time and keeps its error, so a screen can
 * show "what went wrong" next to the button that caused it.
 */
export function useAction() {
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<{ id: string; message: string; retry: () => void } | null>(null);

  const run = useCallback(async <T,>(id: string, fn: () => Promise<T>): Promise<T | undefined> => {
    setBusy(id);
    setError(null);
    try {
      return await fn();
    } catch (e) {
      setError({ id, message: errorMessage(e), retry: () => void run(id, fn) });
      return undefined;
    } finally {
      setBusy(null);
    }
  }, []);

  return { run, busy, error, clearError: () => setError(null) };
}
