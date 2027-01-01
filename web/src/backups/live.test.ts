import { create } from "@bufbuild/protobuf";
import { QueryClient, type InfiniteData } from "@tanstack/react-query";
import { describe, expect, it } from "vitest";
import { EventSchema } from "@/gen/kild/live/v1/live_pb";
import { jsonBytes } from "@/live/frames";
import { applyBackupEvent } from "./live";
import { bk, putBackup } from "./queries";
import type { Backup, BackupDestination, BackupPage, Restore } from "./types";

type Pages = InfiniteData<BackupPage, string | undefined>;
const b = (o: Partial<Backup>): Backup => ({ id: "b1", projectId: "p1", environmentId: "e1", resourceId: "r1", resourceName: "pg", method: "dump", engine: "postgres", state: "queued", trigger: "manual", note: "", sizeBytes: 0, storedBytes: 0, destinationId: "", keyId: "", sha256: "", tiers: [], pinned: false, startedAt: null, finishedAt: null, durationMs: 0, error: null, restoreTest: null, createdAt: "2026-12-13T10:00:00Z", updatedAt: "2026-12-13T10:00:00Z", ...o });
const ev = (topic: string, kind: string, id: string, body?: unknown) => create(EventSchema, { topic, kind, id, payload: body === undefined ? { case: undefined } : { case: "json", value: jsonBytes(body) } });
const seed = (qc: QueryClient, items: Backup[]) => {
  for (const rid of ["r1", ""]) qc.setQueryData<Pages>(bk.list("e1", rid), { pages: [{ items, next: null }], pageParams: [undefined] });
};
const ids = (qc: QueryClient, rid = "r1") => qc.getQueryData<Pages>(bk.list("e1", rid))!.pages[0]!.items.map((x) => `${x.id}:${x.state}`);

describe("backup live events", () => {
  it("an optimistic row makes way for the server's, even when the event came first", () => {
    const qc = new QueryClient();
    seed(qc, []);
    putBackup(qc, b({ id: "tmp_1" }));
    applyBackupEvent(qc, ev("env.e1", "backup.created", "b9", b({ id: "b9" })));
    putBackup(qc, b({ id: "b9" }), "tmp_1");
    expect(ids(qc)).toEqual(["b9:queued"]);
  });

  it("keeps restores and destinations current", () => {
    const qc = new QueryClient();
    qc.setQueryData<Restore[]>(bk.restores("e1"), []);
    const r = { id: "rs", purpose: "restore", targetEnvironmentId: "e1", sourceEnvironmentId: "e1", state: "preparing" } as Restore;
    applyBackupEvent(qc, ev("env.e1", "restore.created", "rs", r));
    applyBackupEvent(qc, ev("env.e1", "restore.updated", "rs", { ...r, state: "ready" }));
    // Restore tests show on their backup's restoreTest, not in the restore list.
    applyBackupEvent(qc, ev("env.e1", "restore.created", "rt", { ...r, id: "rt", purpose: "test" }));
    expect(qc.getQueryData<Restore[]>(bk.restores("e1"))!.map((x) => x.state)).toEqual(["ready"]);

    // Destination events carry no usage: the cached usage stays.
    const d = (id: string, isDefault: boolean) => ({ id, isDefault, usage: { bytes: 5, count: 1 } }) as BackupDestination;
    qc.setQueryData(bk.destinations, [d("a", true), d("b", false)]);
    applyBackupEvent(qc, ev("instance", "backup_destination.updated", "b", { id: "b", isDefault: true }));
    expect(qc.getQueryData<BackupDestination[]>(bk.destinations)!.map((x) => `${x.id}:${x.isDefault}:${x.usage.count}`)).toEqual(["a:false:1", "b:true:1"]);
  });
});
