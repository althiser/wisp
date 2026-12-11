import { useCallback, useEffect, useSyncExternalStore } from "react";
import { ApiError } from "./client";

// A deliberately small query cache: one entry per key, shared by every
// component that reads it, updated in place by server-sent events.

interface Entry {
  data: unknown;
  error: ApiError | null;
  loading: boolean;
  fetcher: (() => Promise<unknown>) | null;
  inflight: Promise<unknown> | null;
  version: number;
  stale: boolean;
  subs: Set<() => void>;
  snapshot: Snapshot<unknown>;
}

export interface Snapshot<T> {
  data: T | undefined;
  error: ApiError | null;
  loading: boolean;
}

const entries = new Map<string, Entry>();

function entry(key: string): Entry {
  let e = entries.get(key);
  if (!e) {
    e = {
      data: undefined,
      error: null,
      loading: false,
      fetcher: null,
      inflight: null,
      version: 0,
      stale: false,
      subs: new Set(),
      snapshot: { data: undefined, error: null, loading: false },
    };
    entries.set(key, e);
  }
  return e;
}

function notify(e: Entry) {
  e.snapshot = { data: e.data, error: e.error, loading: e.loading };
  e.subs.forEach((fn) => fn());
}

export function load(key: string): Promise<unknown> {
  const e = entry(key);
  if (!e.fetcher) return Promise.resolve(e.data);
  if (e.inflight) return e.inflight;
  const version = ++e.version;
  e.loading = true;
  notify(e);
  const p = e.fetcher().then(
    (data) => {
      if (version !== e.version) return;
      e.data = data;
      e.error = null;
      e.stale = false;
    },
    (err: unknown) => {
      if (version !== e.version) return;
      e.error = err instanceof ApiError ? err : new ApiError(0, "internal", "Something went wrong.");
    },
  ).finally(() => {
    if (e.inflight === p) e.inflight = null;
    if (version === e.version) {
      e.loading = false;
      notify(e);
    }
  });
  e.inflight = p;
  return p;
}

/** Replace cached data (e.g. from an event or a mutation response). */
export function setData<T>(key: string, update: T | ((prev: T | undefined) => T | undefined)): void {
  const e = entry(key);
  const next = typeof update === "function" ? (update as (p: T | undefined) => T | undefined)(e.data as T | undefined) : update;
  if (next === e.data) return;
  e.data = next;
  e.error = null;
  e.stale = false;
  e.version++; // an older in-flight fetch must not overwrite this
  e.inflight = null;
  e.loading = false;
  notify(e);
}

export function getData<T>(key: string): T | undefined {
  return entries.get(key)?.data as T | undefined;
}

/** Refetch every key that starts with `prefix` and has subscribers. */
export function invalidate(prefix = ""): void {
  for (const [key, e] of entries) {
    if (!key.startsWith(prefix)) continue;
    if (e.subs.size > 0) void load(key);
    else e.stale = true; // kept for instant display, refetched on next mount
  }
}

/** Drop cached data (e.g. on sign-out). Subscribed entries are kept but emptied. */
export function forget(prefix: string, keep: string[] = []): void {
  for (const [key, e] of [...entries]) {
    if (!key.startsWith(prefix) || keep.includes(key)) continue;
    if (e.subs.size === 0) {
      entries.delete(key);
    } else {
      e.data = undefined;
      e.version++;
      e.inflight = null;
      notify(e);
    }
  }
}

const empty: Snapshot<never> = { data: undefined, error: null, loading: false };
const noop = () => () => {};

/**
 * Read a cached query. `key` null means "not yet". Data is fetched on
 * first mount and kept; events keep it fresh afterwards.
 */
export function useQuery<T>(key: string | null, fetcher: () => Promise<T>): Snapshot<T> & { reload: () => Promise<unknown> } {
  if (key) entry(key).fetcher = fetcher;

  const subscribe = useCallback(
    (fn: () => void) => {
      if (!key) return () => {};
      const e = entry(key);
      e.subs.add(fn);
      return () => e.subs.delete(fn);
    },
    [key],
  );
  const snap = useSyncExternalStore(key ? subscribe : noop, () => (key ? (entry(key).snapshot as Snapshot<T>) : empty));

  useEffect(() => {
    if (!key) return;
    const e = entry(key);
    if ((e.data === undefined || e.stale) && !e.inflight) void load(key);
  }, [key]);

  const reload = useCallback(() => (key ? load(key) : Promise.resolve()), [key]);
  return { ...snap, reload };
}
