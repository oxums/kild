// The tab inside a panel's tab is in the address too. The page writes it there and reads it from there, so it could
// go round in circles, lose what else the address says, or show one resource at the section of another.
import { QueryClientProvider, useQuery } from "@tanstack/react-query";
import { act, useSyncExternalStore } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { envQuery } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { setSection, useSection } from "@/data/store";
import { CanvasPage } from "./CanvasPage";

type Search = Record<string, string | undefined>;
const at = vi.hoisted(() => ({ search: {} as Record<string, string | undefined>, writes: 0, told: new Set<() => void>(), open: (_id: string, _tab: string) => {} }));
const useSearch = () => useSyncExternalStore((f) => (at.told.add(f), () => at.told.delete(f)), () => at.search);
const navigate = vi.hoisted(() => ({ search }: { search: (s: Record<string, string | undefined>) => Record<string, string | undefined> }) => {
  at.search = JSON.parse(JSON.stringify(search(at.search)));
  at.writes++;
  at.told.forEach((f) => f());
});
vi.mock("@/app/router", () => ({ canvasRoute: { fullPath: "", useParams: () => ({ projectId: "p", envId: "e" }), useSearch: () => useSearch() } }));
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => navigate }));
vi.mock("@/canvas/CanvasView", () => ({ CanvasView: ({ onOpenResource }: { onOpenResource: typeof at.open }) => ((at.open = onOpenResource), null) }));
vi.mock("@/panel/ServicePanel", () => ({ ServicePanel: ({ resourceId, tab }: { resourceId: string; tab: string }) => (useQuery(envQuery("e")), <p>{`${resourceId} ${tab} ${useSection(resourceId)}`}</p>) }));
vi.mock("@/panel/VolumePanel", () => ({ VolumePanel: () => null }));
vi.mock("@/panel/files/FilePanel", () => ({ FilePanel: () => null }));
vi.mock("@/buckets/BucketPanel", () => ({ BucketPanel: () => null, useIsBucket: () => false }));
vi.mock("@/queues/QueuePanel", () => ({ QueuePanel: () => null, useIsQueue: () => false }));
vi.mock("@/kv/KVPanel", () => ({ KVPanel: () => null, useIsKV: () => false }));
vi.mock("@/vm/VMPanel", () => ({ VMPanel: () => null }));
vi.mock("@/vm/queries", () => ({ useIsVM: () => false }));
vi.mock("@/envs/travel/UndoBar", () => ({ UndoBar: () => null }));
vi.mock("@/live/LiveProvider", () => ({ useEnvLive: () => {} }));
vi.mock("@/iac/api", () => ({ useManaged: () => {} }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let el: HTMLDivElement;
let root: Root;
const shown = () => el.querySelector("p")?.textContent;
/** Somebody comes to this address: a reload, a link, Back from another page. */
const come = async (search: Search) => {
  at.search = search;
  at.writes = 0;
  root = createRoot(el);
  await act(async () => root.render(<QueryClientProvider client={queryClient}><CanvasPage /></QueryClientProvider>));
};

beforeEach(() => {
  setApi({ environmentView: () => new Promise(() => {}) } as unknown as KildApi);
  el = document.body.appendChild(document.createElement("div"));
});
afterEach(async () => {
  await act(async () => root.unmount());
  el.remove();
  queryClient.clear();
});

it("shows what the address says, and writes the section of the open resource into it and of no other", async () => {
  const link = { sel: "pg", tab: "data", sub: "availability", vp: "1,2,1" };
  await come(link);
  expect(shown()).toBe("pg data availability");
  expect(at.search).toEqual(link);
  expect(at.writes).toBe(0);

  await act(async () => setSection("pg", "pooling"));
  expect(at.search).toEqual({ ...link, sub: "pooling" });
  expect(at.writes).toBe(1);

  await act(async () => at.open("other", "data"));
  expect(shown()).toBe("other data browse");
  expect(at.search).toEqual({ sel: "other", tab: "data", vp: "1,2,1" });

  await act(async () => at.open("pg", "data")); // as it was left
  expect(shown()).toBe("pg data pooling");
  expect(at.search).toEqual({ ...link, sub: "pooling" });

  await act(async () => root.unmount());
  await come(link); // Back to an address from before that
  expect(shown()).toBe("pg data availability");
  expect(at.search).toEqual(link);
});

it("leaves the deployment that is open behind when another resource is opened", async () => {
  await come({ sel: "a", tab: "deployments", dep: "a-dep", logs: "x" });
  await act(async () => at.open("a", "metrics"));
  expect(at.search).toEqual({ sel: "a", tab: "metrics", dep: "a-dep", logs: "x" });
  await act(async () => at.open("b", "metrics"));
  expect(at.search).toEqual({ sel: "b", tab: "metrics" });
});

it("does not ask without end for an environment that fails", async () => {
  let asked = 0;
  setApi({ environmentView: () => (++asked > 9 ? new Promise(() => {}) : Promise.reject(new ApiError(404, "Not found"))) } as unknown as KildApi);
  await come({ sel: "a", tab: "metrics" });
  await act(async () => new Promise((r) => setTimeout(r, 50)));
  expect(asked).toBeLessThan(4);
});
