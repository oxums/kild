import { describe, expect, it } from "vitest";
import { chooseVariables, snippet } from "./logic";

describe("chooseVariables", () => {
  const cache = { name: "cache" };
  const jobs = { name: "jobs" };
  it("never replaces a variable: another store or queue gets names of its own", () => {
    expect(chooseVariables("kv", cache, { REDIS_URL: "${{ Redis.REDIS_URL }}" }).variables).toEqual({ CACHE_REDIS_URL: "REDIS_URL" });
    expect(chooseVariables("kv", cache, { REDIS_URL: "x", CACHE_REDIS_URL: "y" }).variables).toEqual({ CACHE_REDIS_URL_2: "REDIS_URL" });
    const first = chooseVariables("queue", { name: "mail" }, {}).variables;
    const have = Object.fromEntries(Object.entries(first).map(([n, k]) => [n, `\${{ mail.${k} }}`]));
    const second = chooseVariables("queue", jobs, have);
    expect(second.variables).toEqual({ JOBS_SQS_QUEUE_URL: "SQS_QUEUE_URL", SQS_ACCESS_KEY_ID: "SQS_ACCESS_KEY_ID", SQS_SECRET_ACCESS_KEY: "SQS_SECRET_ACCESS_KEY" }); // the endpoint and region serve both
    const third = chooseVariables("queue", { name: "logs" }, { ...have, SQS_ACCESS_KEY_ID: "${{ jobs.SQS_ACCESS_KEY_ID }}", SQS_SECRET_ACCESS_KEY: "${{ jobs.SQS_SECRET_ACCESS_KEY }}" });
    expect(third.names).toMatchObject({ keyId: "LOGS_SQS_ACCESS_KEY_ID", secret: "LOGS_SQS_SECRET_ACCESS_KEY" });
  });
  it("keeps an SQS endpoint that is not Kild's and names its own", () => {
    const c = chooseVariables("queue", jobs, { AWS_ENDPOINT_URL_SQS: "http://localstack:4566" });
    expect(c.names.endpoint).toBe("JOBS_AWS_ENDPOINT_URL_SQS");
    expect(snippet("queue", "node", { names: c.names })).toContain("endpoint: process.env.JOBS_AWS_ENDPOINT_URL_SQS");
  });
});
