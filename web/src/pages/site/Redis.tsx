import { useState, type FormEvent } from "react";
import { Power, RotateCw } from "lucide-react";
import { api, ApiError, errorMessage } from "../../api/client";
import { storeRedis, storeSite, useRedis } from "../../api/queries";
import type { Redis, RedisState, Site } from "../../api/types";
import { Button, Card, Field, Input, LoadError, Notice, Problem, SectionTitle, Skeleton, StatusLabel } from "../../components/ui";
import { Dialog, Disclosure } from "../../components/overlay";
import { formatBytes, timeAgo, useNow } from "../../lib/format";
import type { Tone } from "../../lib/status";
import { Stat } from "./Overview";

/** What Redis is, in one plain line. */
export const REDIS_WHAT = "Redis is a small, fast database apps use for queues, caching and sign-in sessions.";

const stateLabel: Record<RedisState, [string, Tone]> = {
  off: ["Off", "idle"],
  stopped: ["Stopped with the site", "idle"],
  installing: ["Downloading", "busy"],
  starting: ["Starting", "busy"],
  running: ["Running", "ok"],
  stopping: ["Stopping", "busy"],
  crashed: ["Stopped after repeated crashes", "bad"],
  failed: ["Couldn't start", "bad"],
};

/**
 * "Turn on Redis" for the inline offers (environment row, failed deploy).
 * After it, the site needs a restart (or a new deploy) to get REDIS_URL;
 * the site's own pending notice says so.
 */
export function TurnOnRedis({
  site,
  size = "sm",
  variant = "secondary",
  label = "Turn on Redis",
  onDone,
}: {
  site: Site;
  size?: "sm" | "md";
  variant?: "primary" | "secondary";
  label?: string;
  onDone?: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  async function run() {
    setBusy(true);
    setError(null);
    try {
      storeRedis(site.name, await api.enableRedis(site.name));
      onDone?.();
      storeSite(await api.site(site.name));
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }
  return (
    <span className="inline-flex flex-col items-start gap-1">
      <Button size={size} variant={variant} busy={busy} onClick={() => void run()} icon={<Power aria-hidden className="size-4" />}>
        {label}
      </Button>
      {error && (
        <span role="alert" className="text-[12.5px] text-bad">
          {error}
        </span>
      )}
    </span>
  );
}

/** The site's Redis: off with a "Turn on" offer, or its state, memory and keys with Restart and Turn off. */
export function RedisArea({ site }: { site: Site }) {
  const redis = useRedis(site.name);
  if (site.type === "static") return null;
  return (
    <section className="flex flex-col gap-3">
      <SectionTitle>Redis</SectionTitle>
      {redis.error && !redis.data ? (
        <LoadError message={redis.error.message} onRetry={() => void redis.reload()} />
      ) : !redis.data ? (
        <Skeleton className="h-20 w-full" />
      ) : redis.data.state === "off" ? (
        <RedisOff site={site} redis={redis.data} />
      ) : (
        <RedisOn site={site} redis={redis.data} />
      )}
    </section>
  );
}

function RedisOff({ site, redis }: { site: Site; redis: Redis }) {
  return (
    <Card className="flex flex-col gap-3 px-5 py-4 sm:flex-row sm:items-center sm:justify-between">
      <div className="flex flex-col gap-0.5">
        {redis.needed && <p className="text-[14.5px] font-medium">This project uses Redis.</p>}
        <p className="text-[14px] text-muted">{REDIS_WHAT}</p>
        {redis.dataKept && <p className="text-[13.5px] text-muted">Its data from before is kept and will be used again.</p>}
        {redis.ownUrl && <p className="text-[13.5px] text-muted">This site has its own REDIS_URL setting, which it keeps using.</p>}
      </div>
      <TurnOnRedis site={site} size="md" variant={redis.needed ? "primary" : "secondary"} />
    </Card>
  );
}

function RedisOn({ site, redis }: { site: Site; redis: Redis }) {
  const now = useNow(15_000);
  const [act, setAct] = useState<"restart" | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [turningOff, setTurningOff] = useState(false);
  const [label, tone] = stateLabel[redis.state];
  const running = redis.state === "running";

  async function restart() {
    setAct("restart");
    setError(null);
    try {
      storeRedis(site.name, await api.restartRedis(site.name));
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setAct(null);
    }
  }

  const progress =
    redis.state === "installing" && redis.progress?.receivedBytes != null
      ? ` ${formatBytes(redis.progress.receivedBytes)}${redis.progress.totalBytes ? ` of ${formatBytes(redis.progress.totalBytes)}` : ""}`
      : "";

  return (
    <>
      {redis.full && running && (
        <Problem message="Redis is nearly full. When it is full, the app can't save anything new to it. Raise its memory limit below, or have the app delete old data." />
      )}
      {redis.error && <Problem message={redis.error.message} />}
      {error && <Problem message={error} />}
      {redis.ownUrl && (
        <Notice>This site has its own REDIS_URL setting, so it doesn't use this Redis. Remove that setting under Environment to use it.</Notice>
      )}
      <Card className="flex flex-col gap-3 px-5 py-4 sm:flex-row sm:items-center sm:justify-between">
        <StatusLabel tone={tone} className="text-[14.5px]">
          {label}
          {progress}
        </StatusLabel>
        <div className="flex flex-wrap gap-2">
          <Button size="sm" busy={act === "restart"} disabled={redis.state === "installing"} onClick={() => void restart()} icon={<RotateCw aria-hidden className="size-4" />}>
            Restart
          </Button>
          <Button size="sm" onClick={() => setTurningOff(true)} icon={<Power aria-hidden className="size-4" />}>
            Turn off
          </Button>
        </div>
      </Card>
      <dl className="grid grid-cols-2 gap-3">
        <Stat
          label="Memory used"
          value={running && redis.usedMemoryBytes !== null ? `${formatBytes(redis.usedMemoryBytes)} of ${formatBytes(redis.maxMemoryBytes)}` : null}
          bad={redis.full}
        />
        <Stat label="Keys" value={running && redis.keys !== null ? String(redis.keys) : null} />
      </dl>
      <p className="-mt-1 text-[12.5px] text-faint">
        {running && redis.measuredAt ? `Measured ${timeAgo(redis.measuredAt, now)}. The site finds it through REDIS_URL.` : "The site finds it through REDIS_URL."}
      </p>
      <Disclosure label="Advanced">
        <MemoryLimit site={site} redis={redis} />
      </Disclosure>
      <TurnOff site={site} open={turningOff} onClose={() => setTurningOff(false)} />
    </>
  );
}

function MemoryLimit({ site, redis }: { site: Site; redis: Redis }) {
  const current = Math.round(redis.maxMemoryBytes / (1 << 20));
  const [mb, setMb] = useState(String(current));
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [saved, setSaved] = useState(false);

  async function save(e: FormEvent) {
    e.preventDefault();
    const n = Number(mb);
    if (!Number.isInteger(n) || n < 16 || n > 65536) {
      setError("Use a whole number of MB from 16 to 65536.");
      return;
    }
    setBusy(true);
    setError(null);
    try {
      storeRedis(site.name, await api.setRedisMemory(site.name, n));
      setSaved(true);
    } catch (err) {
      setError(err instanceof ApiError && err.fields?.maxMemoryMB ? err.fields.maxMemoryMB : errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <form onSubmit={save} noValidate className="flex flex-col gap-3 sm:flex-row sm:items-end">
      <Field label="Memory limit (MB)" hint={saved ? "Saved. It applies at once." : "Redis keeps its data in memory, up to this much."} error={error} className="max-w-xs">
        {(p) => (
          <Input
            {...p}
            inputMode="numeric"
            autoComplete="off"
            value={mb}
            onChange={(e) => {
              setMb(e.target.value.replace(/[^\d]/g, ""));
              setError(null);
              setSaved(false);
            }}
          />
        )}
      </Field>
      <Button type="submit" busy={busy} disabled={mb === String(current)} className="sm:mb-[22px]">
        Save
      </Button>
    </form>
  );
}

function TurnOff({ site, open, onClose }: { site: Site; open: boolean; onClose: () => void }) {
  const [keep, setKeep] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function turnOff() {
    setBusy(true);
    setError(null);
    try {
      storeRedis(site.name, await api.disableRedis(site.name, keep));
      storeSite(await api.site(site.name));
      onClose();
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog
      open={open}
      onClose={onClose}
      title="Turn off Redis?"
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button variant={keep ? "primary" : "danger"} busy={busy} onClick={() => void turnOff()}>
            {keep ? "Turn off" : "Turn off and delete"}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3 text-[14.5px]">
        <p className="text-muted">The site stops getting REDIS_URL at its next restart.</p>
        <label className="flex items-start gap-3">
          <input type="radio" name="redis-data" className="mt-1 size-4 shrink-0 accent-accent" checked={keep} onChange={() => setKeep(true)} />
          <span>
            Keep the data
            <span className="block text-[13px] text-muted">Turning Redis on again brings it back.</span>
          </span>
        </label>
        <label className="flex items-start gap-3">
          <input type="radio" name="redis-data" className="mt-1 size-4 shrink-0 accent-accent" checked={!keep} onChange={() => setKeep(false)} />
          <span>
            Delete the data
            <span className="block text-[13px] text-muted">Everything in it is removed. This can't be undone.</span>
          </span>
        </label>
        {error && (
          <p role="alert" className="text-[13.5px] text-bad">
            {error}
          </p>
        )}
      </div>
    </Dialog>
  );
}
