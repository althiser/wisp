// A dependency-free build for scripts/test-service.ps1: copies src/ to dist/.
const fs = require("fs");
const path = require("path");

const out = path.join(__dirname, "dist");
fs.rmSync(out, { recursive: true, force: true });
fs.mkdirSync(out, { recursive: true });
fs.copyFileSync(path.join(__dirname, "src", "index.html"), path.join(out, "index.html"));
console.log("built dist/index.html");
