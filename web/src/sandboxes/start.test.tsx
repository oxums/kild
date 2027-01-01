import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { MockServer } from "@/mock/server";
import { confirm } from "@/ui/confirm";
import { toast, type ToastOptions } from "@/ui/toast";
import { resumeSandbox, sandboxMenu } from "./actions";
import { sandboxesApi, setSandboxesApi, type Sandbox } from "./api";
import { createMockSandboxes } from "./mock";

vi.mock("@/nodes/mock", () => ({ mockNodes: () => ({ options: () => ({}) }) }));
vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
const said = vi.hoisted(() => [] as unknown[]);
vi.mock("@/ui/toast", () => ({
  toast: Object.assign(vi.fn(), {
    promise: vi.fn(async (p: Promise<unknown>, m: { success: (v: unknown) => unknown; error: unknown }) => {
      try {
        const v = await p;
        said.push(m.success(v));
        return v;
      } catch (e) {
        said.push(typeof m.error === "function" ? m.error(e) : { title: m.error });
        throw e;
      }
    }),
  }),
}));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const item = (s: Sandbox, label: string) => {
  const e = sandboxMenu(s, () => {}).find((x) => x.kind === "item" && x.label === label);
  return e?.kind === "item" ? e : undefined;
};
const FILES = "Resume without its memory…";

describe("resume without its memory", () => {
  let envId: string;
  beforeEach(() => {
    vi.clearAllMocks();
    said.length = 0;
    const server = new MockServer();
    envId = server.state.environments[0]!.id;
    setSandboxesApi(createMockSandboxes(server, { latency: 0, boot: 0 }));
  });
  afterEach(() => setSandboxesApi(null));

  it("is offered only for a paused sandbox of a backend with warm starts", async () => {
    const s = await sandboxesApi.create(envId, { name: "a" });
    expect(s.startedFrom).toBe("cold");
    expect((await sandboxesApi.create(envId, { name: "b" })).startedFrom).toBe("snapshot");
    expect(item(s, FILES)).toBeUndefined();
    const paused = await sandboxesApi.pause(s.id);
    expect(item(paused, FILES)).toBeTruthy();
    expect(item({ ...paused, startedFrom: undefined }, FILES)).toBeUndefined();
  });

  it("offers it when the memory cannot go on, and asks before it does it", async () => {
    const s = await sandboxesApi.pause((await sandboxesApi.create(envId, { name: "old kernel" })).id);
    await expect(resumeSandbox(s)).rejects.toMatchObject({ status: 409 });
    const offer = said[0] as ToastOptions;
    expect(offer.action?.label).toBe(FILES);
    vi.mocked(confirm).mockResolvedValueOnce(false);
    offer.action!.onClick();
    await vi.waitFor(() => expect(confirm).toHaveBeenCalledTimes(1));
    expect((await sandboxesApi.list(envId))[0]!.state).toBe("paused");
    offer.action!.onClick();
    await vi.waitFor(async () => expect((await sandboxesApi.list(envId))[0]!.state).toBe("running"), 3000);
    expect(vi.mocked(confirm).mock.lastCall![0].body).toContain("Its files are kept");
    expect(toast.promise).toHaveBeenCalledTimes(2);
  });

  it("does not offer it for another refusal", async () => {
    const s = await sandboxesApi.create(envId, { name: "c" });
    await sandboxesApi.remove(s.id);
    await expect(resumeSandbox({ ...s, state: "paused" })).rejects.toMatchObject({ status: 404 });
    expect((said[0] as ToastOptions).action).toBeUndefined();
  });
});
