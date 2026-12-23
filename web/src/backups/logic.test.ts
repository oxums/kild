import { describe, expect, it } from "vitest";
import { ApiError } from "@/api/api";
import type { EnvironmentView, Resource } from "@/api/types";
import { parseCron } from "@/forms/cron";
import { cannotBackUp, counterpart, explainSchedule, groupByDay, nextRunsIn, problemOf, restoreProgress, retentionReach, retentionSummary, stepsOf, subjectOf, targetMismatch, tierChips, wizard, zoneOr } from "./logic";
import { parseLogText } from "./RunLogs";
import type { Backup } from "./types";

const res = (o: Partial<Resource>): Resource => ({ id: "r", environmentId: "e1", kind: "service", name: "r", hostname: "r", icon: { kind: "emoji", value: "x" }, internalHost: "", position: { x: 0, y: 0 }, volumes: [], references: [], ...o });
const view = (resources: Resource[]): EnvironmentView => ({ environment: { id: "e1", projectId: "p", name: "prod", protected: false, headRevision: 1 }, resources, wires: [], changeset: null, seq: 0 }) as unknown as EnvironmentView;
const bk = (o: Partial<Backup>): Backup => ({ id: "b", projectId: "p", environmentId: "e1", resourceId: "r", resourceName: "Postgres", method: "dump", engine: "postgres", state: "succeeded", trigger: "schedule", note: "", sizeBytes: 1, storedBytes: 1, destinationId: "d", keyId: "k", sha256: "", tiers: [], pinned: false, startedAt: null, finishedAt: null, durationMs: 0, error: null, restoreTest: null, createdAt: new Date().toISOString(), updatedAt: new Date().toISOString(), ...o });

describe("subject", () => {
  const pg = res({ id: "pg", kind: "database", name: "Postgres", source: { image: "postgres:17" }, volumes: [{ id: "v1", name: "pg-data", usedBytes: 0, sizeBytes: 0, mountPath: "/var/lib/postgresql/data" }] });
  const web = res({ id: "web", name: "Web", volumes: [{ id: "v2", name: "uploads", usedBytes: 0, sizeBytes: 0, mountPath: "/up" }] });
  const v = view([pg, web]);

  it("backs a database's data volume up through the database", () => {
    expect(subjectOf(v, "v1")).toMatchObject({ resourceId: "pg", kind: "database", engine: "postgres", viaVolume: { id: "v1" } });
  });
  it("backs any other volume up as files", () => {
    expect(subjectOf(v, "v2")).toMatchObject({ resourceId: "v2", kind: "volume", name: "uploads" });
  });
  it("refuses resources that keep no data", () => {
    expect(cannotBackUp({ kind: "function" })).toMatch(/keeps no data/);
    expect(cannotBackUp({ kind: "database" })).toBe(false);
  });
  it("finds the counterpart in another environment by name, then by engine", () => {
    expect(counterpart(pg, view([res({ id: "x", kind: "database", name: "Postgres" })]))?.id).toBe("x");
    expect(counterpart(pg, view([res({ id: "y", kind: "database", name: "db", source: { image: "postgres:16" } })]))?.id).toBe("y");
  });
});

describe("schedules", () => {
  it("describes a cron in the policy's zone", () => {
    expect(explainSchedule("0 3 * * *", "Europe/Rome")).toMatchObject({ ok: true, text: "Every day at 03:00 Europe/Rome" });
    expect(explainSchedule("0 3 * * *", "UTC").text).toBe("Every day at 03:00 UTC");
    expect(explainSchedule("61 * * * *", "UTC").ok).toBe(false);
  });
  it("steps runs on the zone's wall clock", () => {
    const c = parseCron("0 3 * * *");
    if ("error" in c) throw new Error(c.error);
    // 2026-07-01 00:00Z; Rome is UTC+2 in summer, so 03:00 there is 01:00Z.
    const [first] = nextRunsIn(c, new Date("2026-07-01T00:00:00Z"), 1, "Europe/Rome");
    expect(first?.toISOString()).toBe("2026-07-01T01:00:00.000Z");
    // Winter: UTC+1.
    const [w] = nextRunsIn(c, new Date("2026-01-10T12:00:00Z"), 1, "Europe/Rome");
    expect(w?.toISOString()).toBe("2026-01-11T02:00:00.000Z");
    expect(nextRunsIn(c, new Date("2026-01-10T12:00:00Z"), 2, "UTC").map((d) => d.toISOString())).toEqual(["2026-01-11T03:00:00.000Z", "2026-01-12T03:00:00.000Z"]);
  });
  it("falls back to UTC for an unknown zone", () => {
    expect(zoneOr("Mars/Olympus")).toBe("UTC");
    expect(zoneOr("America/New_York")).toBe("America/New_York");
  });
});

describe("retention", () => {
  it("says what is kept", () => {
    expect(retentionSummary({ keepLast: 7, hourly: 0, daily: 7, weekly: 4, monthly: 6 })).toBe("Keeps the last 7, 7 daily, 4 weekly and 6 monthly backups; pinned ones are always kept");
    expect(retentionSummary({ keepLast: 0, hourly: 0, daily: 0, weekly: 0, monthly: 0 })).toMatch(/every backup/);
  });
  it("estimates how far back it reaches", () => {
    expect(retentionReach({ keepLast: 7, hourly: 0, daily: 7, weekly: 4, monthly: 6 })).toBe("about 6 months");
    expect(retentionReach({ keepLast: 0, hourly: 24, daily: 0, weekly: 0, monthly: 0 })).toBe("about 24 hours");
  });
});

describe("timeline", () => {
  it("groups by local day, newest first", () => {
    const now = new Date("2026-12-13T12:00:00").getTime();
    const g = groupByDay([bk({ id: "a", createdAt: new Date(now - 3600_000).toISOString() }), bk({ id: "b", createdAt: new Date(now - 86_400_000).toISOString() }), bk({ id: "c", createdAt: new Date(now - 3 * 86_400_000).toISOString() })], now);
    expect(g.map((x) => x.label.split(" ")[0])).toEqual(["Today", "Yesterday", expect.any(String)]);
    expect(g[0]!.items[0]!.id).toBe("a");
  });
  it("orders tier chips biggest first and hides 'last'", () => {
    expect(tierChips(["last", "daily", "monthly", "weekly"])).toEqual(["monthly", "weekly", "daily"]);
  });
});

describe("restore", () => {
  it("runs the wizard forward and never back once started", () => {
    let s = wizard({ step: "backup" }, { type: "pickBackup", id: "b1" });
    expect(s).toMatchObject({ step: "target", backupId: "b1" });
    s = wizard(s, { type: "pickTarget", envId: "e2", resourceId: "r2" });
    expect(s).toMatchObject({ targetEnvId: "e2", targetResourceId: "r2" });
    expect(wizard(s, { type: "back" }).step).toBe("backup");
    s = wizard(s, { type: "started", restoreId: "rs" });
    expect(wizard(s, { type: "back" }).step).toBe("progress");
    expect(wizard(s, { type: "pickBackup", id: "other" }).backupId).toBe("b1");
  });
  it("explains a mismatched target", () => {
    expect(targetMismatch(bk({}), res({ kind: "database", name: "Cache", source: { image: "redis:7" } }))).toMatch(/runs redis/);
    expect(targetMismatch(bk({}), res({ kind: "volume", name: "v" }))).toMatch(/restores into a database/);
    expect(targetMismatch(bk({ method: "archive", engine: "" }), res({ kind: "database", name: "db" }))).toMatch(/not a running database/);
    expect(targetMismatch(bk({}), res({ kind: "database", name: "pg2", source: { image: "postgres:16" } }))).toBeNull();
    expect(targetMismatch(bk({ engine: "mysql" }), res({ kind: "database", name: "m", source: { image: "mariadb:11" } }))).toBeNull();
    // Engine names match the server's: a mongo dump restores into a mongo image.
    expect(targetMismatch(bk({ engine: "mongo" }), res({ kind: "database", name: "docs", source: { image: "mongo:8.0" } }))).toBeNull();
    expect(targetMismatch(bk({ engine: "dragonfly" }), res({ kind: "database", name: "cache", source: { image: "docker.dragonflydb.io/dragonflydb/dragonfly:v2.2.0" } }))).toBeNull();
    expect(targetMismatch(bk({ engine: "qdrant" }), res({ kind: "database", name: "vec", source: { image: "redis:7" } }))).toMatch(/runs redis/);
  });
  it("derives steps and progress", () => {
    expect(stepsOf({ steps: [], state: "restoring" }).map((s) => s.state)).toEqual(["done", "running", "pending", "pending"]);
    expect(restoreProgress({ steps: [], state: "ready" })).toBe(1);
    const step = (name: string, state: "done" | "running") => ({ name, state, startedAt: null, finishedAt: null, message: "" });
    expect(restoreProgress({ steps: [step("a", "done"), step("b", "running")], state: "restoring" })).toBe(0.75);
  });
});

describe("errors and logs", () => {
  it("turns an ApiError into what / why / fix", () => {
    const p = problemOf(new ApiError(409, "Volume full", "The disk has 0b free. Run kild doctor to see why.", "disk_full"));
    expect(p).toEqual({ code: "disk_full", what: "Volume full", why: "The disk has 0b free.", fix: "Run kild doctor to see why." });
    expect(problemOf({ code: "x", what: "w", why: "y", fix: "f" }).fix).toBe("f");
  });
  it("splits core/backup's \"why Fix: fix\" detail and dr.Error's optional fields", () => {
    const p = problemOf(new ApiError(412, "This backup needs another master key", "It was encrypted with master key k1. Fix: Load key k1 and retry.", "wrong_key"));
    expect(p).toMatchObject({ why: "It was encrypted with master key k1.", fix: "Load key k1 and retry." });
    expect(problemOf({ code: "file_missing", what: "The file is gone", command: "kild export" })).toEqual({ code: "file_missing", what: "The file is gone", why: "", fix: "`kild export`" });
  });
  it("doesn't tell to try again what can't work the second time", () => {
    expect(problemOf(new ApiError(403, "Not allowed", "forbidden: you may not deploy this resource", "forbidden"))).toMatchObject({ why: "You may not deploy this resource.", fix: expect.stringContaining("Ask an owner or admin") });
    expect(problemOf(new ApiError(422, "Postgres 17 can't go back to 15", "An older version does not read the data of a newer one.", "pg_downgrade")).fix).toBe("");
    expect(problemOf(new ApiError(503, "The server is busy", "", "busy")).fix).toContain("Try again");
  });
  it("parses timestamped log text", () => {
    const l = parseLogText("2026-12-13T03:00:01.000Z INFO started\nno stamp ERROR here\n", 4);
    expect(l[0]).toMatchObject({ seq: 5, timeMs: Date.parse("2026-12-13T03:00:01Z"), text: "INFO started", stream: "stdout" });
    expect(l[1]).toMatchObject({ seq: 6, stream: "stderr", text: "no stamp ERROR here" });
    // core/backup's own format: UTC without a zone, two spaces.
    const s = parseLogText("2026-12-13 03:00:01  FAILED: The destination is full\n", 0);
    expect(s[0]).toMatchObject({ timeMs: Date.parse("2026-12-13T03:00:01Z"), text: "FAILED: The destination is full", stream: "stderr" });
  });
});
