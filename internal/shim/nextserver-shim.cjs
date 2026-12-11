'use strict';
// NextServer graceful-shutdown preload shim (from spike S3).
// Loaded via NODE_OPTIONS=--require "<forward-slash path>/nextserver-shim.cjs".
// NextServer rewrites this file at startup; edit internal/shim/nextserver-shim.cjs.
//
// Connects to the per-process named pipe named in NEXTSERVER_SHUTDOWN_PIPE,
// says "hello <pid>", and on a "shutdown" line raises SIGTERM inside the
// process (process.emit) so handlers registered with process.on('SIGTERM')
// run. With no SIGTERM listener it raises SIGINT; with neither it exits the
// process itself with code 143, as POSIX would. Each case is acknowledged
// with "ack SIGTERM", "ack SIGINT" or "ack exit".
(function nextserverShim() {
  const ENV = 'NEXTSERVER_SHUTDOWN_PIPE';
  const debug = process.env.NEXTSERVER_SHIM_DEBUG === '1';
  const log = (msg) => { if (debug) { try { process.stderr.write(`[nextserver-shim ${process.pid}] ${msg}\n`); } catch {} } };

  let isMain = true;
  try { isMain = require('worker_threads').isMainThread; } catch {}
  if (!isMain) { log('worker thread: inert'); return; }

  // A package manager (npm, pnpm, yarn run as Node) or tsx's launcher only
  // starts the app in a child process. Stay inert there and keep the
  // variable, so the app itself connects (NextServer accepts a descendant
  // of the root for such launches).
  const entry = String(process.argv[1] || '').replace(/\\/g, '/').toLowerCase();
  if (/\/(npm-cli|npx-cli|pnpm|pnpx|yarn)\.c?m?js$/.test(entry) || /\/(npm|pnpm|yarn)\/bin\/[^/]+$/.test(entry) ||
      /\/tsx\/dist\/cli\.c?m?js$/.test(entry)) {
    log('wrapper ' + entry + ': inert, leaving the pipe to the app');
    return;
  }

  const pipe = process.env[ENV];
  // Remove the variable so processes the app spawns (workers, child_process)
  // never connect to this process's pipe. NODE_OPTIONS still loads the shim
  // there, where it stays inert.
  delete process.env[ENV];
  if (!pipe) { log('no pipe in env: inert'); return; }

  const net = require('net');
  let fired = false;
  let sock;
  const reply = (s) => { try { sock.write(s + '\n'); } catch {} };
  const shutdown = (source) => {
    if (fired) return;
    fired = true;
    const term = process.listenerCount('SIGTERM');
    const int = process.listenerCount('SIGINT');
    log(`shutdown via ${source}; SIGTERM listeners=${term} SIGINT listeners=${int}`);
    // The signal-name argument is required: Next.js's cleanup switches on it.
    if (term > 0) { reply('ack SIGTERM'); process.emit('SIGTERM', 'SIGTERM'); }
    else if (int > 0) { reply('ack SIGINT'); process.emit('SIGINT', 'SIGINT'); }
    else { reply('ack exit'); log('no handlers: process.exit(143)'); setImmediate(() => process.exit(143)); }
  };

  try {
    sock = net.connect(pipe);
  } catch (e) { log('connect threw: ' + e.message); return; }
  sock.setEncoding('utf8');
  sock.unref(); // never keep the event loop alive
  sock.on('connect', () => { log('connected ' + pipe); reply(`hello ${process.pid}`); });
  let buf = '';
  sock.on('data', (d) => {
    buf += d;
    let i;
    while ((i = buf.indexOf('\n')) >= 0) {
      const line = buf.slice(0, i).trim();
      buf = buf.slice(i + 1);
      if (line === 'shutdown') shutdown('pipe');
    }
  });
  // Pipe errors or NextServer going away: do nothing. The app keeps running;
  // NextServer's kill-on-close Job Object cleans up if NextServer itself dies.
  sock.on('error', (e) => log('pipe error: ' + e.message));
  sock.on('close', () => log('pipe closed'));
  if (debug) process.on('exit', (c) => log('exit code=' + c));
})();
