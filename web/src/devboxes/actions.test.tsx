// What a failed Stop or Delete of a dev box leaves behind: the server's words
// on screen, the dev box as it was, and "Remove anyway" only where it helps.
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { deleteDevbox as sdkDelete } from "@/gen/api/sdk.gen";
import { answer, question } from "@/peers/signin/again";
import { confirm } from "@/ui/confirm";
import { toast, Toaster } from "@/ui/toast";
import { deleteDevbox, openEditor, openPort, rebuildDevbox, stopDevbox } from "./actions";
import { devboxesApi, setDevboxesApi, type Devbox, type DevboxesApi } from "./api";
import { devboxOf, qks } from "./queries";

vi.mock("@/app/router", () => ({ router: { navigate: vi.fn() } }));
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: ({ children }: { children: React.ReactNode }) => <a href="/">{children}</a> }));
vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/gen/api/sdk.gen", async (real) => ({ ...(await real<object>()), deleteDevbox: vi.fn(async () => ({})) }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const B = { id: "devbox_1", projectId: "prj_1", name: "web main", ownerId: "u1", state: "running", repository: "acme/web", idleReason: "terminal", nodeName: "berlin" } as Devbox;
const STAYS = new ApiError(502, "Could not delete the dev box", "Its volume is busy. On its machine run `sudo rm -rf /srv/x`.", "delete_failed");
const me = { id: "u1", manager: false };
const remove = vi.fn<DevboxesApi["remove"]>();
const stop = vi.fn<DevboxesApi["stop"]>();
const text = () => document.body.textContent ?? "";
const kept = () => devboxOf("prj_1", B.id);

let el: HTMLDivElement;
let root: Root;
beforeEach(async () => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  remove.mockReset().mockResolvedValue();
  stop.mockReset();
  setDevboxesApi({ remove, stop } as unknown as DevboxesApi);
  queryClient.setQueryData(qks.list("prj_1"), { items: [B] });
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  await act(async () => root.render(<Toaster />));
});
afterEach(() => {
  act(() => {
    toast.dismiss();
    root.unmount();
  });
  el.remove();
  queryClient.clear();
  vi.clearAllMocks();
  setDevboxesApi(null);
});

it("an error the guide explains links to its place there, any other does not", async () => {
  const open = vi.spyOn(window, "open").mockReturnValue(null);
  const says = (docs: unknown) => Object.assign(new ApiError(503, "Node not reachable", "berlin is off."), { problem: { docs } });
  stop.mockRejectedValueOnce(says("https://docs.example/devboxes#nodes"));
  await act(async () => expect(stopDevbox(B, me)).rejects.toThrow());
  const link = [...document.querySelectorAll("button")].find((b) => b.textContent === "Open the guide")!;
  act(() => link.click());
  expect(open).toHaveBeenCalledWith("https://docs.example/devboxes#nodes", "_blank", "noopener");
  act(() => toast.dismiss());
  stop.mockRejectedValueOnce(says("javascript:alert(1)"));
  await act(async () => expect(stopDevbox(B, me)).rejects.toThrow());
  expect(text()).toContain("berlin is off.");
  expect(text()).not.toContain("Open the guide");
});

describe("a dev box that cannot be deleted", () => {
  it("is offered to be forgotten, saying where the rest stays, and only then with force", async () => {
    remove.mockRejectedValueOnce(STAYS);
    let gone: boolean | undefined;
    await act(async () => void (gone = await deleteDevbox(B)));
    expect(vi.mocked(confirm).mock.calls[1]![0]).toMatchObject({ title: "Remove web main from Kild anyway?", danger: true, hold: true, body: { props: { text: STAYS.detail, lead: expect.stringContaining("on node berlin") } } });
    expect(remove.mock.calls).toEqual([["devbox_1"], ["devbox_1", true]]);
    expect(gone).toBe(true);
    expect(kept()).toBeUndefined();
    expect(text()).toContain("Copy cleanup commands");
  });
  it("stays when that is declined", async () => {
    remove.mockRejectedValueOnce(STAYS);
    vi.mocked(confirm).mockResolvedValueOnce(true).mockResolvedValueOnce(false);
    await act(async () => expect(await deleteDevbox(B)).toBe(false));
    expect(remove).toHaveBeenCalledTimes(1);
    expect(kept()).toEqual(B);
  });
  it("is not forgotten for any other error", async () => {
    remove.mockRejectedValueOnce(new ApiError(503, "Node not reachable", "berlin is not connected", "node_unreachable"));
    await act(async () => expect(deleteDevbox(B)).rejects.toMatchObject({ code: "node_unreachable" }));
    expect(confirm).toHaveBeenCalledTimes(1);
    expect(kept()).toEqual(B);
    expect(text()).toContain("berlin is not connected");
  });
  it("says force in the request only then", async () => {
    setDevboxesApi(null);
    await devboxesApi.remove("devbox_1");
    expect(vi.mocked(sdkDelete).mock.lastCall![0].query).toEqual({ confirm: "true", force: undefined });
    await devboxesApi.remove("devbox_1", true);
    expect(vi.mocked(sdkDelete).mock.lastCall![0].query).toEqual({ confirm: "true", force: true });
  });
});

it("a failed stop says why, and what the dev box really does is read again", async () => {
  stop.mockImplementation(async () => {
    queryClient.setQueryData(qks.list("prj_1"), { items: [{ ...B, state: "stopping", idleReason: undefined }] }); // its event came first
    throw new ApiError(502, "Could not stop the dev box", "Its sandbox did not answer.", "backend_error");
  });
  await act(async () => expect(stopDevbox(B, me)).rejects.toMatchObject({ status: 502 }));
  expect(text()).toContain("Couldn't stop web main");
  expect(text()).toContain("Its sandbox did not answer.");
  expect(queryClient.getQueryState(qks.list("prj_1"))!.isInvalidated).toBe(true); // an open page reads it again: running, with its countdown
});

describe("a rebuild", () => {
  it("says the files are lost when there is no volume, also after a failed setup", async () => {
    const rebuild = vi.fn(async () => B);
    setDevboxesApi({ rebuild } as unknown as DevboxesApi);
    await act(async () => rebuildDevbox({ ...B, state: "setup_failed" }));
    expect(vi.mocked(confirm).mock.calls[0]![0]).toMatchObject({ title: "Rebuild web main and lose its files?", danger: true, hold: true });
    vi.mocked(confirm).mockClear();
    await act(async () => rebuildDevbox({ ...B, state: "setup_failed", volumeDriver: "v/local" }));
    expect(confirm).not.toHaveBeenCalled();
    expect(rebuild).toHaveBeenCalledTimes(2);
  });
});

describe("the editor", () => {
  const port = { port: 13337, editor: true, url: "https://e", openUrl: "https://e/?kild_token=t", message: "" };
  it("is asked for again when the copy here says it does not listen, and opens once it does", async () => {
    const w = { opener: 1, location: { href: "" }, close: vi.fn() };
    vi.stubGlobal("open", vi.fn(() => w));
    const get = vi.fn(async () => ({ devbox: { ...B, ports: [{ ...port, state: "ready" }] } }));
    setDevboxesApi({ get } as unknown as DevboxesApi);
    await act(async () => openEditor({ ...B, ports: [{ ...port, state: "not_listening" }] } as Devbox));
    expect(w.location.href).toBe(port.openUrl);
    get.mockResolvedValue({ devbox: { ...B, ports: [{ ...port, state: "not_listening", message: "The editor did not start: read /tmp/kild-editor.log." }] } });
    await act(async () => openEditor(B));
    expect(w.close).toHaveBeenCalled();
    expect(text()).toContain("read /tmp/kild-editor.log");
  });
  it("and a port open after the password, for who came through the main instance", async () => {
    queryClient.setQueryData(qk.session, { user: { id: "u1" }, throughMain: true, mustConfirm: true } as never);
    const w = { opener: 1, location: { href: "" }, close: vi.fn() };
    const open = vi.fn(() => w);
    vi.stubGlobal("open", open);
    const web = { ...port, port: 3000, editor: false, openUrl: "https://web/?kild_token=t", state: "ready" };
    const get = vi.fn(async () => ({ devbox: { ...B, ports: [web] } }));
    setDevboxesApi({ get } as unknown as DevboxesApi);
    const seen = { ...B, ports: [{ ...web, openUrl: undefined }] } as Devbox; // the server keeps the key until then
    let done = openPort(seen, 3000);
    expect(question.get()).not.toBe(0);
    answer(false);
    await done;
    expect(open).not.toHaveBeenCalled();
    expect(get).not.toHaveBeenCalled();
    done = openPort(seen, 3000);
    answer(true);
    await act(async () => done);
    expect(w.location.href).toBe(web.openUrl);
  });
});
