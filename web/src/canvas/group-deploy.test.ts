// "Deploy all" on a group: what is staged for its services goes out and nothing else does. When that fails, or the person
// says no to the deletes in it, nothing is deployed at all.
import { beforeEach, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { runAction } from "@/actions/registry";
import { queryClient } from "@/app/queryClient";
import { bulk } from "@/bulk/api";
import { pendingUpload, queueUpload } from "@/panel/upload";
import { confirm } from "@/ui/confirm";
import { gk } from "./groups";
import type { Group } from "./groups-api";
import { canvasHandle, type CanvasApi } from "./handle";
// oxlint-disable-next-line import/no-unassigned-import -- registers the group actions
import "./groups-actions";

vi.mock("@/ui/confirm", () => ({ confirm: vi.fn() }));
vi.mock("@/ui/toast", () => ({ toast: Object.assign(vi.fn(), { promise: vi.fn(async (p: Promise<unknown>) => p) }) }));
vi.mock("@/bulk/api", () => ({ bulk: vi.fn(async () => ({ results: [] })) }));

const E = "env_t";
const applyChangeset = vi.fn<KildApi["applyChangeset"]>();
const service = (id: string, volumes: string[] = []) => ({ id, name: id, kind: "service", position: { x: 0, y: 0 }, volumes: volumes.map((v) => ({ id: v, name: v })) });
const change = (op: string, id: string) => ({ id: `${op}:${id}`, op, resourceId: id, resourceName: id, path: "" });
const deployAll = () => runAction("group.deploy", { envId: E, view: "canvas", subject: { group: "g" } });
const settle = () => new Promise((r) => setTimeout(r, 20));

beforeEach(() => {
  vi.clearAllMocks();
  applyChangeset.mockReset().mockImplementation(async (_, input) => ({ revision: 2, deployments: (input.resources ?? []).filter((id) => id === "res_new").map((resourceId) => ({ resourceId }) as never) }));
  setApi({ applyChangeset } as unknown as KildApi);
  // In the group: one as it is, a new one with its new volume, one that is going to be deleted. Beside it: a new one and a deleted one.
  queryClient.setQueryData(qk.env(E), {
    environment: { id: E },
    resources: [service("res_same"), service("res_new", ["res_vol"]), service("res_old"), service("res_other"), service("res_gone")],
    changeset: { id: "cs", changes: [change("create", "res_new"), change("create", "res_vol"), change("delete", "res_old"), change("create", "res_other"), change("delete", "res_gone")] },
  });
  queryClient.setQueryData<Group[]>(gk(E), [{ id: "g", title: "", x: 0, y: 0, w: 9, h: 9, folded: true, members: ["res_same", "res_new", "res_old"] }]);
  canvasHandle.set({ envId: E, cards: () => [] } as unknown as CanvasApi);
});

const needsYes = () => applyChangeset.mockRejectedValueOnce(new ApiError(428, "Confirmation required", "", "confirmation_required"));

it("applies what is staged for its services with what belongs to them, and deploys the rest once", async () => {
  queueUpload(E, "res_other", { name: "src", files: [] });
  needsYes();
  vi.mocked(confirm).mockResolvedValue(true);
  deployAll();
  await settle();
  const sent = applyChangeset.mock.lastCall![1];
  expect(sent.confirmDestructive).toBe(true);
  expect(sent.resources!.toSorted()).toEqual(["res_new", "res_old", "res_vol"]);
  expect(JSON.stringify(vi.mocked(confirm).mock.lastCall![0])).toContain("res_old");
  expect(JSON.stringify(vi.mocked(confirm).mock.lastCall![0])).not.toContain("res_gone");
  expect(vi.mocked(bulk).mock.calls.map((c) => c.slice(1, 3))).toEqual([["redeploy", ["res_same"]]]);
  expect(pendingUpload("res_other")).toBeDefined(); // its service does not exist yet: the folder waits on
});

it.each([
  ["the answer is no", () => (needsYes(), vi.mocked(confirm).mockResolvedValue(false))],
  ["applying fails", () => applyChangeset.mockRejectedValueOnce(new ApiError(409, "Conflict"))],
])("deploys nothing when %s", async (_, given) => {
  given();
  deployAll();
  await settle();
  expect(applyChangeset).toHaveBeenCalledTimes(1);
  expect(bulk).not.toHaveBeenCalled();
});

it("stops nothing before the answer is yes", async () => {
  vi.mocked(confirm).mockResolvedValue(false);
  runAction("group.stop", { envId: E, view: "canvas", subject: { group: "g" } });
  await settle();
  expect(confirm).toHaveBeenCalledTimes(1);
  expect(bulk).not.toHaveBeenCalled();
});
