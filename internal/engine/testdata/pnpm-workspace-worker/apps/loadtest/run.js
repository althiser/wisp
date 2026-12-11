// A load generator: has a start script, but must never run on a server.
console.error("loadtest must not be started by NextServer");
process.exit(1);
