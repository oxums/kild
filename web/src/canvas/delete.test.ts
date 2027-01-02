// What was never deployed has no delete to stage: it goes at once, with everything that was set, and no Undo brings it
// back. Every way to delete asks before that, once, and an Undo of what went with it leaves nothing that waits for it.
import { createRoot } from "react-dom/client";
import { flushSync } from "react-dom";
import { beforeEach, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { bulk } from "@/bulk/api";
import { runBulk } from "@/bulk/ops";
import { setKVApi } from "@/kv/api";
import { setQueuesApi } from "@/queues/api";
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

/** What the question says. */
function said() {
  const el = document.createElement("div");
  const root = createRoot(el);
  flushSync(() => root.render(vi.mocked(confirm).mock.lastCall![0].body));
  const text = el.textContent;
  root.unmount();
  return text;
}
/** The message after a bulk delete, for what the server answered. */
async function after(ids: string[], staged: string[]) {
  vi.mocked(bulk).mockResolvedValueOnce({ action: "delete", results: ids.map((resourceId) => ({ resourceId, ok: true })), succeeded: ids.length, failed: 0, changeset: changes("delete", ...staged) });
  await runBulk(E, "delete", ids);
  const { success } = vi.mocked(toast.promise).mock.lastCall![1] as { success(r: unknown): { title: string; description?: string; undo?: unknown } };
  const t = success(await vi.mocked(toast.promise).mock.lastCall![0]);
  return { text: `${t.title} ${t.description}`, undo: !!t.undo };
}

it("asks once for several queues and stores with what each holds, and calls staged only what is", async () => {
  vi.mocked(confirm).mockResolvedValue(true);
  let answer = () => {};
  const view = vi.fn(() => new Promise((r) => (answer = () => r({ total: 37, graceMs: 1000 }))));
  setQueuesApi({ view } as unknown as Parameters<typeof setQueuesApi>[0]);
  setKVApi({ view: async () => Promise.reject(new Error("busy")) } as unknown as Parameters<typeof setKVApi>[0]);
  queryClient.setQueryData(qk.env(E), { resources: [{ ...service("jobs"), kind: "queue" }, { ...service("flags"), kind: "kv" }, { ...service("mails"), kind: "queue" }, service("web", ["jobs"])], changeset: changes("create", "mails") });

  const first = after(["jobs", "flags", "mails"], ["jobs", "flags"]);
  await runBulk(E, "delete", ["jobs", "flags", "mails"]); // pressed again while the server is still asked what they hold
  expect(confirm).not.toHaveBeenCalled();
  answer();
  const { text, undo } = await first;
  expect(confirm).toHaveBeenCalledTimes(1);
  expect(bulk).toHaveBeenCalledTimes(1);
  expect(view).toHaveBeenCalledTimes(1); // the one never deployed holds nothing
  for (const part of ["37", "busy", "mails", "web"]) expect(said()).toContain(part);
  expect(text).toMatch(/mails.*never deployed.*staged/);
  expect(undo).toBe(true);

  const gone = await after(["mails"], []);
  expect(gone.text).not.toMatch(/staged|Deploy to/);
  expect(gone.undo).toBe(false);
});
