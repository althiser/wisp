"use strict";
// The nextserver-p4 web app (Phase 4 acceptance). Plain Node, so it builds
// and starts the same way in Docker and in NextServer.
//
//   GET  /            {"ok":true,...}: the health path
//   GET  /data        what the data comparison reads: row counts and checksums,
//                     pgcrypto, Redis, the uploads, the worker's heartbeat
//   POST /write?body=x  adds a note row and an upload file notes/<id>.txt
const http = require("http");
const crypto = require("crypto");
const fs = require("fs");
const path = require("path");
const { Pool } = require("pg");
const { splitDbSet, redisCheck, uploadsReport } = require("./lib");

const port = Number(process.env.PORT || 3000);
// In Docker the port is published from the container's own address; under
// NextServer the site listens where NextServer says (HOSTNAME=127.0.0.1).
const host = process.platform === "win32" ? process.env.HOSTNAME || "127.0.0.1" : "0.0.0.0";
const pool = new Pool({ connectionString: process.env.DATABASE_URL, max: 4, connectionTimeoutMillis: 5000 });
pool.on("error", (e) => console.error("database pool:", e.message));

const PROBE = "nextserver-p4";
const PROBE_SHA = crypto.createHash("sha256").update(PROBE).digest("hex");

async function data() {
  const out = {
    ok: false,
    app: "nextserver-p4 fixture",
    platform: process.platform,
    at: new Date().toISOString(),
    db: { ok: false },
    redis: { ok: false },
    uploads: { ok: false },
    worker: { ok: false },
    settings: { splitDb: splitDbSet(), databaseUrl: Boolean(process.env.DATABASE_URL), redisUrl: Boolean(process.env.REDIS_URL), uploadsDir: Boolean(process.env.UPLOADS_DIR) },
  };
  try {
    const { rows } = await pool.query(
      `select
         (select count(*) from items)::int as items,
         (select count(*) from notes)::int as notes,
         (select md5(coalesce(string_agg(id || ':' || name || ':' || token || ':' || encode(sha, 'hex'), ',' order by id), '')) from items) as items_md5,
         (select md5(coalesce(string_agg(id || ':' || body, ',' order by id), '')) from notes) as notes_md5,
         (select body from notes order by id desc limit 1) as latest_note,
         encode(digest($1::text, 'sha256'), 'hex') as probe,
         current_setting('server_version') as server_version`,
      [PROBE]
    );
    const r = rows[0];
    out.db = {
      ok: true, items: r.items, notes: r.notes, itemsMd5: r.items_md5, notesMd5: r.notes_md5,
      latestNote: r.latest_note, pgcrypto: r.probe === PROBE_SHA, serverVersion: r.server_version,
    };
  } catch (e) {
    out.db = { ok: false, error: e.message };
  }
  try {
    const { rows } = await pool.query(
      "select platform, beats::int as beats, extract(epoch from now() - beat_at)::float as age from worker_heartbeat where id = 1"
    );
    out.worker = rows.length
      ? { ok: true, platform: rows[0].platform, beats: rows[0].beats, ageSeconds: Math.round(rows[0].age * 10) / 10 }
      : { ok: false, error: "no heartbeat yet" };
  } catch (e) {
    out.worker = { ok: false, error: e.message };
  }
  out.redis = await redisCheck(process.env.REDIS_URL);
  try {
    out.uploads = uploadsReport(process.env.UPLOADS_DIR);
  } catch (e) {
    out.uploads = { ok: false, error: e.message };
  }
  out.ok = out.db.ok && out.db.pgcrypto && out.redis.ok && out.uploads.ok;
  return out;
}

async function write(body) {
  const { rows } = await pool.query("insert into notes (body) values ($1) returning id", [body]);
  const id = rows[0].id;
  const dir = path.join(process.env.UPLOADS_DIR, "notes");
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, id + ".txt"), body + "\n");
  return { id, body };
}

function send(res, status, obj) {
  res.writeHead(status, { "Content-Type": "application/json", "Cache-Control": "no-store" });
  res.end(JSON.stringify(obj) + "\n");
}

const server = http.createServer(async (req, res) => {
  const u = new URL(req.url, "http://localhost");
  try {
    if (u.pathname === "/" && req.method === "GET") {
      return send(res, 200, { ok: true, app: "nextserver-p4 fixture", platform: process.platform });
    }
    if (u.pathname === "/data" && req.method === "GET") {
      return send(res, 200, await data());
    }
    if (u.pathname === "/write" && req.method === "POST") {
      const body = u.searchParams.get("body") || "";
      if (!/^[A-Za-z0-9._-]{1,80}$/.test(body)) return send(res, 400, { error: "body must be 1-80 of A-Z a-z 0-9 . _ -" });
      if (!process.env.UPLOADS_DIR) return send(res, 500, { error: "UPLOADS_DIR is not set" });
      return send(res, 200, await write(body));
    }
    send(res, 404, { error: "not found" });
  } catch (e) {
    send(res, 500, { error: e.message });
  }
});

server.listen(port, host, () => console.log(`nextserver-p4 web listening on ${host}:${port} (${process.platform})`));
for (const sig of ["SIGTERM", "SIGINT"]) {
  process.on(sig, () => server.close(() => pool.end().finally(() => process.exit(0))));
}
