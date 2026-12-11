"use strict";
// The nextserver-p4 migration: compose's one-time "migrate" service
// (restart "no"), which NextServer's import turns into the release command.
// Idempotent: it creates the tables if missing, seeds notes only when the
// table is empty and the uploads only when they have no manifest. So on an
// imported copy (data already there) it changes nothing, and a failed copy
// shows up as different data instead of being papered over.
const { Client } = require("pg");
const { seedUploads } = require("./lib");

async function connect() {
  for (let i = 1; ; i++) {
    const c = new Client({ connectionString: process.env.DATABASE_URL, connectionTimeoutMillis: 5000 });
    try {
      await c.connect();
      return c;
    } catch (e) {
      if (i >= 15) throw e;
      console.log(`migrate: database not ready (${e.message}); retrying`);
      await new Promise((r) => setTimeout(r, 2000));
    }
  }
}

async function main() {
  const c = await connect();
  try {
    await c.query("create table if not exists notes (id serial primary key, body text not null, created_at timestamptz not null default now())");
    await c.query("create table if not exists worker_heartbeat (id int primary key, platform text not null, beats bigint not null, beat_at timestamptz not null)");
    const { rows } = await c.query("select count(*)::int as n from notes");
    if (rows[0].n === 0) {
      await c.query("insert into notes (body) select 'seed note ' || g from generate_series(1, 25) as g");
      console.log("migrate: seeded 25 notes");
    } else {
      console.log(`migrate: notes already has ${rows[0].n} rows`);
    }
  } finally {
    await c.end();
  }
  seedUploads(process.env.UPLOADS_DIR);
  console.log("migrate: done");
}

main().then(
  () => process.exit(0),
  (e) => { console.error("migrate failed:", e.message); process.exit(1); }
);
