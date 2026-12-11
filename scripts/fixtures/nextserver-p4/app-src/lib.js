"use strict";
// Shared by server.js, worker.js and migrate.js. No dependencies beyond pg:
// Redis is spoken directly (RESP), so the fixture installs one package.
const crypto = require("crypto");
const fs = require("fs");
const net = require("net");
const path = require("path");

// The split database settings (DB_HOST, DB_PORT, DB_USER, DB_PASSWORD,
// DB_NAME) as a pg client config. The worker connects with these only.
function splitDbConfig() {
  return {
    host: process.env.DB_HOST,
    port: Number(process.env.DB_PORT || 5432),
    user: process.env.DB_USER,
    password: process.env.DB_PASSWORD,
    database: process.env.DB_NAME,
    connectionTimeoutMillis: 5000,
  };
}

function splitDbSet() {
  return ["DB_HOST", "DB_PORT", "DB_USER", "DB_PASSWORD", "DB_NAME"].every((k) => Boolean(process.env[k]));
}

function encode(args) {
  let s = "*" + args.length + "\r\n";
  for (const a of args) {
    const b = Buffer.from(String(a));
    s += "$" + b.length + "\r\n" + b.toString("binary") + "\r\n";
  }
  return Buffer.from(s, "binary");
}

// Parses one RESP reply from buf at pos; returns [value, nextPos] or null
// when more bytes are needed. Errors come back as {error}.
function parseReply(buf, pos) {
  const eol = buf.indexOf("\r\n", pos);
  if (eol < 0) return null;
  const type = String.fromCharCode(buf[pos]);
  const line = buf.toString("utf8", pos + 1, eol);
  switch (type) {
    case "+": return [line, eol + 2];
    case "-": return [{ error: line }, eol + 2];
    case ":": return [Number(line), eol + 2];
    case "$": {
      const n = Number(line);
      if (n < 0) return [null, eol + 2];
      if (buf.length < eol + 2 + n + 2) return null;
      return [buf.toString("utf8", eol + 2, eol + 2 + n), eol + 2 + n + 2];
    }
    default: return [{ error: "unexpected reply " + type }, buf.length];
  }
}

// Checks the Redis named by url: AUTH (if the URL has a password), SELECT
// (if it names a database), PING, SET and GET of a key.
function redisCheck(url, timeoutMs = 3000) {
  return new Promise((resolve) => {
    if (!url) return resolve({ ok: false, error: "REDIS_URL is not set" });
    let u;
    try { u = new URL(url); } catch { return resolve({ ok: false, error: "REDIS_URL is not a URL" }); }
    const cmds = [];
    const user = decodeURIComponent(u.username || "");
    const pass = decodeURIComponent(u.password || "");
    if (pass) cmds.push(user ? ["AUTH", user, pass] : ["AUTH", pass]);
    const db = u.pathname.replace(/^\//, "");
    if (db) cmds.push(["SELECT", db]);
    const key = "nextserver-p4:check";
    const val = crypto.randomBytes(8).toString("hex");
    cmds.push(["PING"], ["SET", key, val, "EX", "60"], ["GET", key]);
    let buf = Buffer.alloc(0);
    const replies = [];
    let done = false;
    const finish = (r) => { if (!done) { done = true; sock.destroy(); resolve(r); } };
    const sock = net.connect({ host: u.hostname, port: Number(u.port || 6379) });
    sock.setTimeout(timeoutMs, () => finish({ ok: false, error: "Redis did not answer within " + timeoutMs + " ms" }));
    sock.on("error", (e) => finish({ ok: false, error: e.code || e.message }));
    sock.on("connect", () => sock.write(Buffer.concat(cmds.map(encode))));
    sock.on("data", (d) => {
      buf = Buffer.concat([buf, d]);
      let pos = 0;
      for (;;) {
        const r = parseReply(buf, pos);
        if (!r) break;
        replies.push(r[0]);
        pos = r[1];
      }
      buf = buf.subarray(pos);
      if (replies.length < cmds.length) return;
      const err = replies.find((r) => r && typeof r === "object" && r.error);
      if (err) return finish({ ok: false, error: err.error.split(" ")[0] });
      const pong = replies[replies.length - 3];
      const got = replies[replies.length - 1];
      finish({ ok: pong === "PONG" && got === val, pong });
    });
  });
}

// Every file under dir (sorted, slash paths) with its sha256, and one
// digest over all of them.
function uploadsReport(dir) {
  if (!dir) return { ok: false, error: "UPLOADS_DIR is not set" };
  if (!fs.existsSync(dir)) return { ok: false, error: "UPLOADS_DIR does not exist" };
  const files = [];
  const walk = (d, rel) => {
    for (const e of fs.readdirSync(d, { withFileTypes: true })) {
      const p = path.join(d, e.name);
      const r = rel ? rel + "/" + e.name : e.name;
      if (e.isDirectory()) walk(p, r);
      else if (e.isFile()) files.push([r, crypto.createHash("sha256").update(fs.readFileSync(p)).digest("hex")]);
    }
  };
  walk(dir, "");
  files.sort((a, b) => (a[0] < b[0] ? -1 : a[0] > b[0] ? 1 : 0));
  const digest = crypto.createHash("sha256").update(files.map((f) => f[0] + ":" + f[1]).join("\n")).digest("hex");
  let hello = null;
  let manifestToken = null;
  try { hello = fs.readFileSync(path.join(dir, "hello.txt"), "utf8"); } catch {}
  try { manifestToken = JSON.parse(fs.readFileSync(path.join(dir, "manifest.json"), "utf8")).token; } catch {}
  return { ok: hello !== null && manifestToken !== null, files: files.length, digest, hello, manifestToken, names: files.map((f) => f[0]) };
}

// A 1x1 PNG, so the uploads hold a binary file too.
const PIXEL_PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==";

// Seeds the uploads folder once: a text file, a nested file, a binary file
// and a manifest with a random token. When the folder already has its
// manifest (as an imported copy must), nothing is written.
function seedUploads(dir) {
  if (!dir) { console.log("migrate: UPLOADS_DIR is not set; no uploads seeded"); return false; }
  const manifest = path.join(dir, "manifest.json");
  if (fs.existsSync(manifest)) { console.log("migrate: uploads already seeded"); return false; }
  fs.mkdirSync(path.join(dir, "nested", "docs"), { recursive: true });
  fs.writeFileSync(path.join(dir, "hello.txt"), "Hello from the nextserver-p4 uploads volume.\n");
  fs.writeFileSync(path.join(dir, "nested", "docs", "readme.md"), "# Nested upload\n\nA file two folders down.\n");
  fs.writeFileSync(path.join(dir, "pixel.png"), Buffer.from(PIXEL_PNG, "base64"));
  fs.writeFileSync(manifest, JSON.stringify({ token: crypto.randomBytes(16).toString("hex"), seededOn: process.platform, at: new Date().toISOString() }) + "\n");
  console.log("migrate: uploads seeded");
  return true;
}

module.exports = { splitDbConfig, splitDbSet, redisCheck, uploadsReport, seedUploads };
