// The background process: a BullMQ worker that doubles n and records the
// last value it saw under worker:last.
const { Redis } = require("ioredis");
const { Worker } = require("bullmq");

const connection = new Redis(process.env.REDIS_URL, { maxRetriesPerRequest: null });
connection.on("error", (e) => console.error("worker redis:", e.message));
const worker = new Worker(
  "jobs",
  async (job) => {
    await connection.set("worker:last", String(job.data.n));
    return job.data.n * 2;
  },
  { connection },
);
worker.on("ready", () => console.log("worker ready"));
worker.on("completed", (job, v) => console.log(`job ${job.id} done: ${v}`));

process.on("SIGTERM", async () => {
  await worker.close();
  connection.disconnect();
  process.exit(0);
});
