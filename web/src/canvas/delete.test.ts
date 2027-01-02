// What was never deployed has no delete to stage: it goes at once, with everything that was set, and no Undo brings it
// back. Every way to delete asks before that, once, and an Undo of what went with it leaves nothing that waits for it.
import { beforeEach, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { bulk } from "@/bulk/api";
import { runBulk } from "@/bulk/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { deleteVolume, remove } from "./ops";

vi.mock("@/ui/confirm", () => ({ confirm: vi.fn() }));
vi.mock("@/ui/toast", () => ({ toast: Object.assign(vi.fn(), { promise: vi.fn(async (p: Promise<unknown>) => p) }) }));
vi.mock("@/bulk/api", () => ({ bulk: vi.fn(async () => ({ results: [] })) }));

const E = "e";
const service = (id: string, waits: string[] = []) => ({ id, name: id, kind: "service", volumes: [], dependsOn: waits.map((s) => ({ service: s, condition: "healthy" })) });
const changes = (op: string, ...ids: string[]) => ({ id: "cs", environmentId: E, changes: ids.map((id) => ({ id, resourceId: id, op, path: "" })) });
const api = { stageDelete: vi.fn(), stageUpdate: vi.fn(), discardChange: vi.fn() };

beforeEach(() => {
  vi.clearAllMocks();
  setApi(api as unknown as KildApi);
  // "new" and the volume "disk" are only staged; "web" waits for "new" and for "old".
  queryClient.setQueryData(qk.env(E), {
    resources: [service("old"), service("new"), service("web", ["old", "new"]), service("other"), { ...service("disk"), kind: "volume" }],
    changeset: changes("create", "new", "disk"),
  });
});

it.each([
  ["a service", () => remove(E, ["new"])],
  ["a volume", () => deleteVolume(E, "disk")],
  ["a selection", () => runBulk(E, "delete", ["other", "disk"])],
])("keeps %s that was never deployed when the answer is no", async (_, run) => {
  vi.mocked(confirm).mockResolvedValue(false);
  await run();
  expect(confirm).toHaveBeenCalledTimes(1);
  expect(api.stageDelete).not.toHaveBeenCalled();
  expect(bulk).not.toHaveBeenCalled();
});

it("asks nothing for what is deployed: that is staged and has an Undo", async () => {
  api.stageDelete.mockResolvedValue(changes("delete", "other"));
  await remove(E, ["other"]);
  await runBulk(E, "delete", ["other"]);
  expect(confirm).not.toHaveBeenCalled();
  expect(vi.mocked(toast).mock.lastCall![0]).toMatchObject({ undo: expect.any(Function) });
  expect(bulk).toHaveBeenCalledTimes(1);
});

it("undoes a mixed delete without making anything wait for what is gone", async () => {
  vi.mocked(confirm).mockResolvedValue(true);
  api.stageDelete.mockResolvedValue(changes("delete", "old"));
  api.stageUpdate.mockResolvedValue(null);
  api.discardChange.mockResolvedValue(null);
  await remove(E, ["old", "new"]);
  expect(confirm).toHaveBeenCalledTimes(1);

  await (vi.mocked(toast).mock.lastCall![0] as { undo(): Promise<void> }).undo();
  expect(api.discardChange.mock.calls).toEqual([[E, "old"]]);
  expect(api.stageUpdate).toHaveBeenCalledWith(E, "web", { dependsOn: [{ service: "old", condition: "healthy" }] });
});
