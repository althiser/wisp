// The website: sets and gets keys and queues BullMQ jobs through REDIS_URL.
//   GET /set?k=a&v=1   SET a 1
//   GET /get?k=a       the value ("" if none)
//   GET /add?n=21      queues a "double" job; answers its id
//   GET /job?id=1      {"state","returnvalue"}
//   GET /             "ok" (health)
const http = require("http");
const { Redis } = require("ioredis");
const { Queue, Job } = require("bullmq");

if (!process.env.REDIS_URL) {
  console.error("REDIS_URL is not set");
  process.exit(1);
}
const redis = new Redis(process.env.REDIS_URL, { maxRetriesPerRequest: null });
redis.on("error", (e) => console.error("redis:", e.message));
const connection = new Redis(process.env.REDIS_URL, { maxRetriesPerRequest: null });
connection.on("error", (e) => console.error("queue redis:", e.message));
const queue = new Queue("jobs", { connection });

const server = http.createServer(async (req, res) => {
  const u = new URL(req.url, "http://x");
  try {
    let body = "ok";
    switch (u.pathname) {
      case "/set":
        await redis.set(u.searchParams.get("k"), u.searchParams.get("v"));
        break;
      case "/get":
        body = (await redis.get(u.searchParams.get("k"))) ?? "";
        break;
      case "/add": {
        const job = await queue.add("double", { n: Number(u.searchParams.get("n")) });
        body = String(job.id);
        break;
      }
      case "/job": {
        const job = await Job.fromId(queue, u.searchParams.get("id"));
        body = JSON.stringify(job ? { state: await job.getState(), returnvalue: job.returnvalue } : null);
        break;
      }
    }
    res.end(body);
  } catch (e) {
    res.statusCode = 500;
    res.end("error: " + e.message);
  }
});
server.listen(Number(process.env.PORT), "127.0.0.1", () => console.log("listening on " + process.env.PORT));

process.on("SIGTERM", async () => {
  server.close();
  await queue.close();
  redis.disconnect();
  connection.disconnect();
  process.exit(0);
});
