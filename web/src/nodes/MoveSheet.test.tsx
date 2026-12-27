// Moving a volume as it is drawn, against the mock backend: choose and move,
// close and open again, cancel, move back; what a node that does not answer
// leaves to do; and that nothing here has a word it should not have.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { setAppContext } from "@/app/context";
import { MockServer } from "@/mock/server";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import type { MenuEntry } from "@/ui/menu-types";
import type { Node } from "./api";
import { LostNode } from "./LostNode";
import { createMockNodes } from "./mock";
import { moveMenu } from "./move-ops";
import { closeMove, openMove } from "./move-store";
import { setPlacementApi, type MovePlan, type PlacementApi } from "./placement-api";
import { createMockPlacement } from "./placement-mock";
import { optionsQuery, usePlaces } from "./placement-queries";
import { PlacementHost } from "./PlacementHost";
import { VolumeNode } from "./VolumeNode";

const live = vi.hoisted(() => new Map<string, Set<(ev: object) => void>>());
vi.mock("@/live/LiveProvider", async (real) => {
  const { useEffect } = await import("react");
  const useTopic = (topic: string | null, on?: (ev: object) => void) =>
    useEffect(() => {
      if (!topic || !on) return;
      const set = live.get(topic) ?? new Set();
      live.set(topic, set.add(on));
      return () => void set.delete(on);
    });
  return { ...(await real<object>()), useTopic, useLiveStatus: () => "open" };
});
vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/ui/toast", () => ({ toast: Object.assign(vi.fn(), { promise: vi.fn(async (p: Promise<unknown>) => p) }) }));
const restored = vi.hoisted(() => ({ create: vi.fn(async () => ({ id: "rst_1", backupId: "bkp_1" })) }));
vi.mock("@/backups/api", async (real) => ({
  ...(await real<object>()),
  backups: { backups: async () => ({ items: [{ id: "bkp_1", state: "succeeded", startedAt: "2026-12-22T03:00:00Z", finishedAt: "2026-12-22T03:01:00Z" }] }), createRestore: restored.create },
}));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;
vi.setConfig({ testTimeout: 30_000 }); // a test here waits several times, each up to 4 s on a busy machine

let el: HTMLDivElement;
let root: Root;
let api: PlacementApi;
let machines: Node[];
/** A mock server whose events arrive, with this many milliseconds between the steps of a move. */
const backend = (step: number) => {
  const server = new MockServer();
  const publish = server.publish.bind(server);
  server.publish = (...a) => {
    const ev = publish(...a);
    live.get(ev.topic)?.forEach((f) => f(ev));
    return ev;
  };
  machines = createMockNodes(server, { latency: 0 }).machines();
  api = createMockPlacement(server, () => machines, { latency: 0, step });
  setPlacementApi(api);
};

const settle = async (rounds = 8) => {
  for (let i = 0; i < rounds; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const until = (check: () => void) => vi.waitFor(async () => (await settle(2), check()), { timeout: 4000 });
const text = () => document.body.textContent ?? "";
const button = (name: string | RegExp) => [...document.querySelectorAll("button")].find((b) => { const t = (b.getAttribute("aria-label") ?? b.textContent ?? "").trim(); return typeof name === "string" ? t === name : name.test(t); });
const press = async (name: string | RegExp) => {
  const b = button(name);
  if (!b) throw new Error(`no button ${String(name)} in: ${text()}`);
  await act(async () => b.click());
  await settle();
};
const type = (id: string, value: string) =>
  act(async () => {
    const input = document.getElementById(id) as HTMLInputElement;
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });

function Page({ env, volume }: { env: string; volume: string }) {
  const places = usePlaces(env, "res", [volume]);
  return (
    <>
      <LostNode envId={env} places={places} />
      <VolumeNode envId={env} volumeId={volume} />
      <PlacementHost />
    </>
  );
}
/** The app at an environment, with a volume's panel open. */
const at = async (env: string, volume: string) => {
  setAppContext({ projectId: "prj_example", envId: env });
  await act(async () => root.render(<QueryClientProvider client={queryClient}><Page env={env} volume={volume} /></QueryClientProvider>));
  await settle();
};
const open = async (env: string, volume: string, to?: string) => {
  await act(async () => openMove(env, volume, to));
  await until(() => expect(document.querySelector('[role="dialog"] fieldset, [role="dialog"] ol')).toBeTruthy());
};

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  backend(3);
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  queryClient.setQueryData(qk.session, { user: { id: "u", role: "member" }, setupComplete: true } as never);
});
afterEach(() => {
  act(() => (closeMove(), root.unmount()));
  el.remove();
  queryClient.clear();
  live.clear();
  vi.clearAllMocks();
  setPlacementApi(null);
});

describe("moving a volume", () => {
  it("is choose and move: nothing else is asked, and it says what it costs first", async () => {
    await at("env_prod", "vol_redis");
    expect(text()).toContain("ampere-1");
    await open("env_prod", "vol_redis");
    expect(text()).toContain("Move Redis to another node");
    expect(text()).toMatch(/Copying takes .* while Redis keeps running\. Then it is stopped for about 15 s\./);
    expect(text()).toContain("It is unreachable: nothing was heard from it."); // attic cannot take it, and says why
    await press("Move to server");
    expect(confirm).not.toHaveBeenCalled();
    await until(() => expect(text()).toContain("Redis is on server"));
    expect(text()).toMatch(/It was stopped for \d+s\./);
    await until(() => expect(text()).toMatch(/The old copy on ampere-1 is kept until/));
    expect(toast).not.toHaveBeenCalled(); // someone was looking
    // Move back opens the choice again, with where it came from chosen.
    await press("Move back…");
    await until(() => expect(button("Move to ampere-1")).toBeTruthy());
    expect(text()).toContain("ampere-1 still has a copy from before");
  });
  it("goes on when it is closed, shows where it is when opened again, and a message says how it ended", async () => {
    await at("env_prod", "vol_redis");
    await open("env_prod", "vol_redis");
    await press("Move to server");
    act(closeMove);
    await until(() => expect(toast).toHaveBeenCalledWith(expect.objectContaining({ title: "Redis is on server", tone: "success" })));
  });
  it("can be cancelled, and says that nothing changed", async () => {
    backend(40);
    await at("env_prod", "vol_redis");
    await open("env_prod", "vol_redis");
    await press("Move to server");
    await until(() => expect(document.querySelector('[role="progressbar"]')).toBeTruthy());
    expect(document.querySelectorAll('[role="dialog"] ol li')).toHaveLength(4);
    await press("Cancel the move");
    await until(() => expect(text()).toContain("The move was cancelled"));
    expect(text()).toContain("Redis is on ampere-1 as before, with its data.");
    expect(button("Try again…")).toBeTruthy();
  });
  it("an old copy is used only after asking", async () => {
    const move = vi.spyOn(api, "move");
    await at("env_prod", "vol_redis");
    await open("env_prod", "vol_redis", "server");
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await press(/^From /);
    await press("Move to server…");
    expect(vi.mocked(confirm).mock.calls[0]![0].body).toMatch(/What was written on ampere-1 after that is not in it/);
    expect(move).not.toHaveBeenCalled();
    await press("Move to server…");
    expect(move.mock.calls[0]![2]).toEqual({ to: "server", data: "there" });
  });
  it("never writes over a copy that may be all there is of some data: use it, or delete it first", async () => {
    const [plan, move, drop] = [api.plan, vi.spyOn(api, "move"), vi.spyOn(api, "deleteCopy")];
    vi.spyOn(api, "plan").mockImplementation(async (env, volume) => {
      const p = await plan(env, volume);
      for (const t of p.targets) if (t.kept) t.kept = { ...t.kept, until: "0001-01-01T00:00:00Z" }; // no end: a person decides
      return p;
    });
    await at("env_prod", "vol_redis");
    await open("env_prod", "vol_redis", "server");
    expect(text()).toContain("The copy on server may hold data nothing else has");
    expect(button(/^Move to server/)).toBeUndefined();
    await press(/^From /);
    expect(button("Move to server…")).toBeTruthy();
    await press("The data as it is now");
    expect(button(/^Move to server/)).toBeUndefined();
    await press("Delete the copy on server…");
    expect(drop).toHaveBeenCalledWith("env_prod", "vol_redis", "server");
    await until(() => expect(button("Move to server")).toBeTruthy()); // no copy there any more
    expect(move).not.toHaveBeenCalled();
  });
  it("a menu has the one entry that applies", async () => {
    const labels = (m: MenuEntry[]) => m.flatMap((e) => (e.kind === "item" ? [e.label] : []));
    await at("env_prod", "vol_redis");
    expect(labels(moveMenu("env_prod", ["res_redis", "vol_redis"]))).toEqual(["Move to another node…", "Move back to server…"]);
    expect(moveMenu("env_prod", ["res_web"])).toEqual([]); // no data: its replicas are placed by themselves
    machines.splice(1);
    await act(async () => void queryClient.invalidateQueries(optionsQuery));
    await settle();
    expect(moveMenu("env_prod", ["vol_redis"])).toEqual([]);
    expect(el.textContent).toBe(""); // one machine: nothing is left of it
  });
});

describe("a node that does not answer", () => {
  it("says since when and why it waits, and how to bring it back", async () => {
    await at("env_staging", "vol_pg");
    expect(text()).toMatch(/attic does not answer since \d\d:\d\d/);
    expect(text()).toContain("pg-data is there, so nothing is started elsewhere by itself: it would start without its data.");
    await press("Bring it back");
    expect(text()).toContain("sudo systemctl status kild-agent");
  });
  it("restores from a backup on another node after saying how old it is, and opens the restore", async () => {
    await at("env_staging", "vol_pg");
    await press("Start it elsewhere…");
    await until(() => expect(text()).toContain("Bring it back: nothing is lost"));
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await press(/^Restore from backup on server/);
    expect(vi.mocked(confirm).mock.calls[0]![0]).toMatchObject({ title: "Restore Postgres from its backup on server?", body: expect.stringMatching(/The newest backup is from .*What was written after that is not in it/) });
    expect(restored.create).not.toHaveBeenCalled();
    await press(/^Restore from backup on server/);
    expect(restored.create).toHaveBeenCalledWith({ backupId: "bkp_1", targetEnvironmentId: "env_staging", targetResourceId: "res_pg" });
  });
  it("without a backup says so, and what is left to do", async () => {
    const p: MovePlan = { ...(await api.plan("env_staging", "vol_pg")), backup: undefined };
    setPlacementApi({ ...api, plan: async () => p });
    await at("env_staging", "vol_pg");
    await open("env_staging", "vol_pg");
    expect(text()).toContain("There is no backup of it, so it cannot be restored");
    expect(button(/^Restore from backup on server/)!.disabled).toBe(true);
    expect(button("Start over with an empty volume")).toBeTruthy();
  });
  it("starts empty only behind a fold, with the volume's name typed", async () => {
    const move = vi.spyOn(api, "move");
    await at("env_staging", "vol_pg");
    await open("env_staging", "vol_pg");
    expect(text()).not.toContain("Type pg-data to confirm");
    await press("Start over with an empty volume");
    await type("k-move-empty", "pg-dat");
    expect(button("Start empty on server")!.disabled).toBe(true);
    await type("k-move-empty", "pg-data");
    await press("Start empty on server");
    expect(move.mock.calls[0]!.slice(2)).toEqual([{ to: "server", data: "empty" }, "pg-data"]);
  });
  it("with no node that can take it, still says what there is to do", async () => {
    const plan = await api.plan("env_staging", "vol_pg");
    setPlacementApi({ ...api, plan: async () => ({ ...plan, targets: plan.targets.map((t) => ({ ...t, fits: false, why: "Its disk is full" })) }) });
    await at("env_staging", "vol_pg");
    await open("env_staging", "vol_pg");
    expect(text()).toContain("Bring it back: nothing is lost");
    expect(button("Restore from backup on another node…")!.disabled).toBe(true);
  });
  it("with shared storage asks whether the silent node is off", async () => {
    const p: MovePlan = { ...(await api.plan("env_staging", "vol_pg")), shared: true };
    const move = vi.fn<PlacementApi["move"]>(async () => ({}));
    setPlacementApi({ ...api, plan: async () => p, move });
    await at("env_staging", "vol_pg");
    await open("env_staging", "vol_pg");
    expect(text()).toContain("two writers would damage it");
    expect(button("Start on server")!.disabled).toBe(true);
    await act(async () => document.querySelector<HTMLInputElement>('[role="dialog"] input[type="checkbox"]')!.click());
    await press("Start on server");
    expect(move.mock.calls[0]!.slice(2)).toEqual([{ to: "server", data: "there", sourceIsOff: true }, "true"]);
  });
  it("with a driver that cannot say whether its storage is shared, asks the same behind a fold", async () => {
    const p: MovePlan = { ...(await api.plan("env_staging", "vol_pg")), cannotCopy: "The volume driver nfs cannot send a volume" };
    const move = vi.fn<PlacementApi["move"]>(async () => ({}));
    setPlacementApi({ ...api, plan: async () => p, move });
    await at("env_staging", "vol_pg");
    await open("env_staging", "vol_pg");
    expect(text()).not.toContain("two writers would damage it");
    await press("Its storage is one that every node reaches");
    expect(button("Start on server")!.disabled).toBe(true);
    await act(async () => document.querySelector<HTMLInputElement>('[role="dialog"] input[type="checkbox"]')!.click());
    await press("Start on server");
    expect(move.mock.calls[0]!.slice(2)).toEqual([{ to: "server", data: "there", sourceIsOff: true }, "true"]);
  });
});

it("has no em dash in anything of placement", async () => {
  const files = import.meta.glob<string>(["./{placement-*,move-*,Placement*,Move*,Lost*,Volume*,Replicas,NodeRole}.ts{,x}"], { query: "?raw", import: "default", eager: true });
  expect(Object.keys(files).length).toBeGreaterThan(10);
  for (const [name, source] of Object.entries(files)) expect(source.includes(String.fromCharCode(0x2014)), name).toBe(false);
});
