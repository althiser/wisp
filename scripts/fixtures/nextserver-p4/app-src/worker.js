"use strict";
// The nextserver-p4 worker: a long-running service from the same build as
// the web app. It connects with the split settings only (DB_HOST, DB_PORT,
// DB_USER, DB_PASSWORD, DB_NAME), never DATABASE_URL, and records a
// heartbeat with its platform, so the data endpoint shows whether the
// worker runs (and where: linux in Docker, win32 under NextServer).
const { Client } = require("pg");
const { splitDbConfig, splitDbSet } = require("./lib");

const interval = Number(process.env.WORKER_INTERVAL_MS || 2000);
let client = null;
let timer = null;

async function beat() {
  try {
    if (!client) {
      const c = new Client(splitDbConfig());
      c.on("error", (e) => { console.error("worker: connection lost:", e.message); client = null; });
      await c.connect();
      client = c;
      console.log(`worker: connected to ${process.env.DB_HOST}:${process.env.DB_PORT || 5432} as ${process.env.DB_USER}`);
    }
    await client.query(
      `insert into worker_heartbeat (id, platform, beats, beat_at) values (1, $1, 1, now())
       on conflict (id) do update set platform = excluded.platform, beats = worker_heartbeat.beats + 1, beat_at = now()`,
      [process.platform]
    );
  } catch (e) {
    console.error("worker:", e.message);
    if (client) { client.end().catch(() => {}); client = null; }
  }
}

console.log(`worker: starting on ${process.platform}, every ${interval} ms; split database settings ${splitDbSet() ? "present" : "MISSING"}`);
beat();
timer = setInterval(beat, interval);
for (const sig of ["SIGTERM", "SIGINT"]) {
  process.on(sig, () => {
    clearInterval(timer);
    const done = () => process.exit(0);
    if (client) client.end().then(done, done); else done();
  });
}
