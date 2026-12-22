import { create } from "@bufbuild/protobuf";
import { QueryClient } from "@tanstack/react-query";
import { describe, expect, it } from "vitest";
import { EventSchema } from "@/gen/kild/live/v1/live_pb";
import { jsonBytes } from "@/live/frames";
import type { PitrStatus, PitrTimeline } from "./api";
import { applyPitrEvent, pk } from "./queries";

const ev = (kind: string, id: string, body?: unknown) => create(EventSchema, { topic: "env.e1", kind, id, payload: body === undefined ? { case: undefined } : { case: "json", value: jsonBytes(body) } });
const live = (o = {}) => ({ resourceId: "pg", state: "protected", chainId: "a", coveredAt: "2026-12-21T14:00:10Z", earliest: null, problem: null, ...o });

function setup() {
  const qc = new QueryClient();
  qc.setQueryData(pk.status("e1", "pg"), { resourceId: "pg", enabled: true, state: "protected", chainId: "a", coveredAt: "2026-12-21T14:00:00Z", earliest: "2026-12-14T14:00:00Z", problem: null, storedBytes: 5 } as PitrStatus);
  qc.setQueryData(pk.timeline("e1", "pg"), { bases: [{ backupId: "b1", chainId: "a", at: "", pinned: false }] } as unknown as PitrTimeline);
  return { qc, send: (e: ReturnType<typeof ev>) => applyPitrEvent(qc, "e1", "pg", e), status: () => qc.getQueryData<PitrStatus>(pk.status("e1", "pg"))!, stale: (k: "status" | "timeline") => qc.getQueryState(pk[k]("e1", "pg"))!.isInvalidated };
}

describe("pitr live events", () => {
  it("move the end, keep the start the event doesn't know, and read nothing again", () => {
    const x = setup();
    x.send(ev("pitr.status", "pg", live()));
    expect(x.status()).toMatchObject({ coveredAt: "2026-12-21T14:00:10Z", earliest: "2026-12-14T14:00:00Z", storedBytes: 5 });
    expect([x.stale("status"), x.stale("timeline")]).toEqual([false, false]);
  });

  it("starting has no end yet: the older archive's stays; the timeline is read again", () => {
    const x = setup();
    x.send(ev("pitr.status", "pg", live({ state: "starting", chainId: "b", coveredAt: null })));
    expect(x.status()).toMatchObject({ state: "starting", chainId: "b", coveredAt: "2026-12-21T14:00:00Z" });
    expect(x.stale("timeline")).toBe(true);
  });

  it("ignores other databases", () => {
    const x = setup();
    x.send(ev("pitr.status", "other", live({ resourceId: "other", state: "attention" })));
    x.send(ev("backup.updated", "b9", { id: "b9", method: "base", resourceId: "other", state: "succeeded" }));
    expect(x.status().state).toBe("protected");
    expect(x.stale("timeline")).toBe(false);
  });

  it("base backups refresh the timeline, dumps don't", () => {
    let x = setup();
    x.send(ev("backup.updated", "b2", { id: "b2", method: "dump", resourceId: "pg", state: "succeeded" }));
    x.send(ev("backup.deleted", "b2"));
    expect(x.stale("timeline")).toBe(false);
    x.send(ev("backup.updated", "b3", { id: "b3", method: "base", resourceId: "pg", state: "succeeded" }));
    expect(x.stale("timeline")).toBe(true);
    x = setup();
    x.send(ev("backup.deleted", "b1"));
    expect(x.stale("timeline")).toBe(true);
  });
});
