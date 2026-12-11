// A tiny background worker: every second it appends a heartbeat line to
// the file named by HEARTBEAT_FILE (a site variable), with its release and
// process name, and it exits cleanly on SIGTERM. The live test reads the
// file to prove that two copies never ran at once.
import { greet } from "@app/shared";

declare const process: {
  env: Record<string, string | undefined>;
  pid: number;
  on(event: string, fn: () => void): void;
  exit(code: number): never;
};
declare function require(name: string): any;

const fs = require("node:fs");
const file = process.env.HEARTBEAT_FILE || "heartbeat.log";
const release = process.env.NEXTSERVER_RELEASE_ID || "?";
const name = process.env.NEXTSERVER_PROCESS || "?";

function line(kind: string): void {
  fs.appendFileSync(file, `${Date.now()} ${kind} release=${release} process=${name} pid=${process.pid}\n`);
}

line("start");
console.log(greet(`worker ${name} of release ${release}`));
const timer = setInterval(() => line("beat"), 1000);
process.on("SIGTERM", () => {
  clearInterval(timer);
  line("stop");
  console.log("worker stopping cleanly");
  process.exit(0);
});
