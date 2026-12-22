import { describe, expect, it } from "vitest";
import type { Supported } from "@/gen/api/types.gen";
import { addressProblem, chooseVariables, configOf, connectionString, DEFAULT_NAMES, endpointOf, groupSupported, LANGS, refersTo, sectionState, snippet, SQS_NAMES, valuesFor } from "./logic";

const off = configOf(undefined);
const on = { ...off, enabled: true };

describe("sectionState", () => {
  it("tells staged from deployed", () => {
    expect(sectionState(off, undefined)).toEqual({ phase: "off", staged: "" });
    expect(sectionState(on, undefined).phase).toBe("turning-on"); // never deployed
    expect(sectionState(on, off).phase).toBe("turning-on");
    expect(sectionState(off, on).phase).toBe("turning-off");
    expect(sectionState(on, on)).toEqual({ phase: "on", staged: "" });
  });
  it("names what else waits for a deploy", () => {
    expect(sectionState({ ...on, public: true }, on).staged).toMatch(/opens/);
    expect(sectionState(on, { ...on, public: true }).staged).toMatch(/closes/);
    expect(sectionState({ ...on, fifo: true }, on).staged).toMatch(/URL/);
    expect(sectionState({ ...on, public: true, addresses: ["203.0.113.7"] }, { ...on, public: true }).staged).toMatch(/addresses/);
    expect(sectionState({ ...on, addresses: ["203.0.113.7"] }, on).staged).toBe(""); // private: they limit nothing
  });
  it("reads a config with no or a broken compat as off", () => {
    expect(configOf({ compat: null })).toEqual(off);
    expect(configOf({ compat: { enabled: true, addresses: null } })).toEqual(on);
  });
});

describe("addressProblem", () => {
  it("takes addresses and ranges of both families", () => {
    for (const ok of ["203.0.113.7", "203.0.113.0/24", "0.0.0.0/0", "2001:db8::1", "2001:db8::/32", " 10.0.0.1 "]) expect(addressProblem(ok, [])).toBeUndefined();
  });
  it("refuses the rest", () => {
    for (const bad of ["example.com", "203.0.113", "256.1.1.1", "1.2.3.4/33", "1.2.3.4/", "1.2.3.4/8/8", "::1/129", "1.2.3.4:80", "a::b::c"]) expect(addressProblem(bad, []), bad).toMatch(/Not an address/);
    expect(addressProblem("10.0.0.1", ["10.0.0.1"])).toMatch(/Already/);
  });
});

const kv = { REDIS_URL: "redis://default:k@kv-cache.internal:6379/0", REDIS_HOST: "kv-cache.internal", REDIS_PORT: "6379", REDIS_PASSWORD: "k", REDIS_PUBLIC_URL: "rediss://default:k@kv-cache-x.apps.example.com:443/0" };
const queue = {
  SQS_QUEUE_URL: "http://kild-queue.internal/123/jobs", AWS_ENDPOINT_URL_SQS: "http://kild-queue.internal", AWS_REGION: "us-east-1", AWS_ACCESS_KEY_ID: "ID", AWS_SECRET_ACCESS_KEY: "S", SQS_ACCESS_KEY_ID: "ID", SQS_SECRET_ACCESS_KEY: "S",
  SQS_PUBLIC_QUEUE_URL: "https://kild.example.com/sqs/123/jobs",
};

describe("values", () => {
  it("puts the outside address in the names the code already reads", () => {
    expect(valuesFor("kv", kv, false).REDIS_URL).toBe(kv.REDIS_URL);
    expect(valuesFor("kv", kv, true)).toEqual({ REDIS_URL: kv.REDIS_PUBLIC_URL, REDIS_HOST: "kv-cache-x.apps.example.com", REDIS_PORT: "443", REDIS_PASSWORD: "k" });
    expect(valuesFor("queue", queue, true)).toMatchObject({ SQS_QUEUE_URL: queue.SQS_PUBLIC_QUEUE_URL, AWS_ENDPOINT_URL_SQS: "https://kild.example.com/sqs", AWS_ACCESS_KEY_ID: "ID" });
    expect(endpointOf(queue.SQS_QUEUE_URL)).toBe(queue.AWS_ENDPOINT_URL_SQS);
  });
  it("keeps the private address while there is no public one", () => {
    const { REDIS_PUBLIC_URL: _, ...priv } = kv;
    expect(valuesFor("kv", priv, true).REDIS_URL).toBe(kv.REDIS_URL);
  });
  it("copies one URL for a store and .env lines for a queue", () => {
    expect(connectionString("kv", kv)).toBe(kv.REDIS_URL);
    expect(connectionString("queue", queue).split("\n")).toEqual(["SQS_QUEUE_URL=http://kild-queue.internal/123/jobs", "AWS_ENDPOINT_URL_SQS=http://kild-queue.internal", "AWS_REGION=us-east-1", "AWS_ACCESS_KEY_ID=ID", "AWS_SECRET_ACCESS_KEY=S"]);
  });
});

describe("refersTo", () => {
  it("matches the resource by name or hostname, and the whole key", () => {
    const r = { name: "Job (new)", hostname: "job-new" };
    expect(refersTo("${{ Job (new).SQS_QUEUE_URL }}", r, "SQS_QUEUE_URL")).toBe(true);
    expect(refersTo("${{job-new.SQS_QUEUE_URL}}", r, "SQS_QUEUE_URL")).toBe(true);
    expect(refersTo("${{ other.SQS_QUEUE_URL }}", r, "SQS_QUEUE_URL")).toBe(false);
    expect(refersTo("${{ job-new.SQS_QUEUE_URL_2 }}", r, "SQS_QUEUE_URL")).toBe(false);
    expect(refersTo(undefined, r, "SQS_QUEUE_URL")).toBe(false); // sealed
  });
});

describe("chooseVariables", () => {
  const cache = { name: "cache" };
  const jobs = { name: "jobs" };
  it("uses the usual names on a service that has none of them", () => {
    expect(chooseVariables("kv", cache, {})).toMatchObject({ variables: { REDIS_URL: "REDIS_URL" }, explicit: false, already: false });
    const c = chooseVariables("queue", jobs, { PORT: "80" });
    expect(c.variables).toEqual({ SQS_QUEUE_URL: "SQS_QUEUE_URL", AWS_ENDPOINT_URL_SQS: "AWS_ENDPOINT_URL_SQS", AWS_REGION: "AWS_REGION", AWS_ACCESS_KEY_ID: "AWS_ACCESS_KEY_ID", AWS_SECRET_ACCESS_KEY: "AWS_SECRET_ACCESS_KEY" });
    expect(c).toMatchObject({ names: DEFAULT_NAMES.queue, explicit: false });
  });
  it.each([{ AWS_ACCESS_KEY_ID: "${{ media.AWS_ACCESS_KEY_ID }}", AWS_SECRET_ACCESS_KEY: "${{ media.AWS_SECRET_ACCESS_KEY }}", AWS_REGION: "auto" }, { AWS_ACCESS_KEY_ID: "AKIA" }, { AWS_SECRET_ACCESS_KEY: undefined }])("moves the pair to its SQS_ names beside other AWS keys (%o)", (have) => {
    const c = chooseVariables("queue", jobs, have);
    expect(c.explicit).toBe(true);
    expect(c.names).toEqual(SQS_NAMES);
    expect(c.variables).toMatchObject({ SQS_ACCESS_KEY_ID: "SQS_ACCESS_KEY_ID", SQS_SECRET_ACCESS_KEY: "SQS_SECRET_ACCESS_KEY" });
    for (const n of Object.keys(have)) expect(c.variables).not.toHaveProperty(n);
  });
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
  it("sees a service that reads the string already, under any name", () => {
    expect(chooseVariables("kv", cache, { CACHE: "${{ cache.REDIS_URL }}" }).already).toBe(true);
    expect(chooseVariables("queue", jobs, { SQS_QUEUE_URL: "${{ mail.SQS_QUEUE_URL }}" }).already).toBe(false);
  });
});

describe("groupSupported", () => {
  const s = (group: string, name: string, summary = ""): Supported => ({ group, name, summary, write: false });
  const list = [s("Strings", "GET", "Reads a value"), s("Strings", "SET"), s("Keys", "DEL")];
  it("groups in order and searches names, groups and summaries", () => {
    expect(groupSupported(list, "").map((g) => [g.group, g.items.length])).toEqual([["Strings", 2], ["Keys", 1]]);
    expect(groupSupported(list, " reads ").flatMap((g) => g.items.map((x) => x.name))).toEqual(["GET"]);
    expect(groupSupported(list, "keys").map((g) => g.group)).toEqual(["Keys"]);
    expect(groupSupported(list, "zz")).toEqual([]);
  });
});

describe("snippets", () => {
  it("read the variables by name in every language, and hold no address or key", () => {
    for (const kind of ["kv", "queue"] as const)
      for (const { value } of LANGS[kind]) {
        const code = snippet(kind, value);
        expect(code, value).toContain(DEFAULT_NAMES[kind].url);
        expect(code, value).not.toMatch(/redis:\/\/|\.internal|:6379|KILD/);
      }
  });
  it("pass the pair by hand only when it is not under its AWS_ names", () => {
    for (const { value } of LANGS.queue) {
      const code = snippet("queue", value, { names: SQS_NAMES });
      expect(code, value).toContain("SQS_ACCESS_KEY_ID");
      expect(code, value).toContain("SQS_SECRET_ACCESS_KEY");
      if (value !== "celery") expect(snippet("queue", value), value).not.toContain("SECRET_ACCESS_KEY");
    }
  });
  it("send a group on a FIFO queue, and give Celery the queue's SQS name", () => {
    expect(snippet("queue", "python", { fifo: true })).toContain("MessageGroupId");
    expect(snippet("queue", "python")).not.toContain("MessageGroupId");
    const celery = snippet("queue", "celery", { queue: "jobs.fifo" });
    expect(celery).toContain('"jobs.fifo": {');
    expect(celery).toContain('task_default_queue = "jobs.fifo"');
    expect(snippet("queue", "cli")).toContain("receive-message --endpoint-url");
    expect(snippet("kv", "cli")).toContain('redis-cli -u "$REDIS_URL"');
    expect(snippet("kv", "cli", { outside: true })).toContain('--sni "$REDIS_HOST"'); // the router finds the store by it
    expect(snippet("kv", "node", { outside: true })).toContain("tls: { servername: new URL(process.env.REDIS_URL).hostname }");
    expect(snippet("kv", "node")).not.toContain("tls");
  });
});
