// A nightly cron job and a queue worker sharing a Redis queue.
import { cron, database, defineProject, image, secret, service } from "./kild.gen.ts";

const jobs = image("ghcr.io/acme/jobs:1.4"); // both run the same image

export default defineProject({ project: "cron-worker", environments: ["production"] }, () => {
  const redis = database("redis", {
    name: "Redis",
    source: image("redis:7"),
    config: { memoryLimit: 256 * 1024 ** 2 },
    variables: { REDIS_PASSWORD: secret("${{ secret(32) }}") },
  });
  const worker = service("worker", {
    name: "Queue worker",
    source: jobs,
    config: { startCommand: "jobs work --queue default", replicas: 2, restartPolicy: "always" },
    variables: { REDIS_URL: redis.ref("REDIS_URL"), CONCURRENCY: "8" },
  });
  const nightly = cron("nightly", {
    name: "Nightly report",
    source: jobs,
    config: { cronSchedule: "0 3 * * *", startCommand: "jobs enqueue nightly-report", restartPolicy: "never" }, // times are UTC
    variables: { REDIS_URL: redis.ref("REDIS_URL") },
  });

  return [redis, worker, nightly];
});
