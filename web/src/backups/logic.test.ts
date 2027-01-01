import { describe, expect, it } from "vitest";
import type { EnvironmentView, Resource } from "@/api/types";
import { parseCron } from "@/forms/cron";
import { nextRunsIn, subjectOf, wizard } from "./logic";

const res = (o: Partial<Resource>): Resource => ({ id: "r", environmentId: "e1", kind: "service", name: "r", hostname: "r", icon: { kind: "emoji", value: "x" }, internalHost: "", position: { x: 0, y: 0 }, volumes: [], references: [], ...o });
const view = (resources: Resource[]): EnvironmentView => ({ environment: { id: "e1", projectId: "p", name: "prod", protected: false, headRevision: 1 }, resources, wires: [], changeset: null, seq: 0 }) as unknown as EnvironmentView;

describe("subject", () => {
  const pg = res({ id: "pg", kind: "database", name: "Postgres", source: { image: "postgres:17" }, volumes: [{ id: "v1", name: "pg-data", usedBytes: 0, sizeBytes: 0, mountPath: "/var/lib/postgresql/data" }] });
  const web = res({ id: "web", name: "Web", volumes: [{ id: "v2", name: "uploads", usedBytes: 0, sizeBytes: 0, mountPath: "/up" }] });
  const v = view([pg, web]);

  it("backs a database's data volume up through the database", () => {
    expect(subjectOf(v, "v1")).toMatchObject({ resourceId: "pg", kind: "database", engine: "postgres", viaVolume: { id: "v1" } });
  });
});

describe("schedules", () => {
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
});
