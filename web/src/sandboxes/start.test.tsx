// Where a sandbox started from (its row's badge) and going on without its
// memory: the menu entry, its confirm, the offer after a refusal, and the mock.
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { MockServer } from "@/mock/server";
import { confirm } from "@/ui/confirm";
import { toast, type ToastOptions } from "@/ui/toast";
import { resumeSandbox, sandboxMenu } from "./actions";
import { sandboxesApi, setSandboxesApi, type Sandbox } from "./api";
import { imageName, startWords } from "./logic";
import { createMockSandboxes } from "./mock";
import { StartBadge } from "./StartBadge";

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

describe("where it started from", () => {
  it("has words for each source", () => {
    expect(startWords({ startedFrom: "snapshot", startMs: 200 })).toBe("Started from a snapshot in 0.2 s");
    expect(startWords({ startedFrom: "pool", startMs: 40 })).toBe("Started on a machine that was waiting in 40 ms");
    expect(startWords({ startedFrom: "resume", startMs: 90 })).toBe("Resumed from its own memory in 90 ms");
    expect(startWords({ startedFrom: "cold", startMs: 1400, startNote: "the image changed since it was made" })).toBe("Started cold in 1.4 s, not from its template: the image changed since it was made");
    expect(startWords({ startedFrom: "cold" })).toBe("Started cold");
    expect(startWords({})).toBe("");
  });
  it("shortens an image to its name and tag", () => {
    expect(imageName("cr.hf.co/lu2000luk/boxes:base-alpine")).toBe("boxes:base-alpine");
    expect(imageName("localhost:5000/a/b@sha256:0e2f")).toBe("b");
    expect(imageName("node:26")).toBe("node:26");
    expect(imageName("sha256:0e2f")).toBe("sha256:0e2f");
  });
  it("keeps the badge's place before there is a time", () => {
    const el = document.createElement("div");
    const root = createRoot(el);
    act(() => root.render(<StartBadge s={{} as Sandbox} />));
    const slot = el.firstElementChild!.className;
    expect(el.textContent).toBe("");
    act(() => root.render(<StartBadge s={{ startedFrom: "snapshot", startMs: 200 } as Sandbox} />));
    expect(el.firstElementChild!.className).toBe(slot);
    expect(el.textContent).toContain("0.2 s");
    act(() => root.unmount());
  });
});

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
