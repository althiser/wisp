// A dependency-free "bundler" for NextServer's live test: copies src/ to
// dist/, renaming app.js to a content-hashed file like Vite would.
const fs = require("fs");
const path = require("path");
const crypto = require("crypto");

const src = path.join(__dirname, "src");
const out = path.join(__dirname, "dist");
fs.rmSync(out, { recursive: true, force: true });
fs.mkdirSync(path.join(out, "assets"), { recursive: true });

const js = fs.readFileSync(path.join(src, "app.js"));
const hash = crypto.createHash("sha256").update(js).digest("hex").slice(0, 8);
const jsName = `app-${hash}.js`;
fs.writeFileSync(path.join(out, "assets", jsName), js);

const title = process.env.SITE_TITLE || "Static fixture";
const html = fs
  .readFileSync(path.join(src, "index.html"), "utf8")
  .replaceAll("%TITLE%", title)
  .replace("%APP%", "/assets/" + jsName);
fs.writeFileSync(path.join(out, "index.html"), html);
console.log("built dist/ with", jsName);
