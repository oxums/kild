// The Instances page as it is drawn, and how this browser asks other instances.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { ask, setPeersApi, setRemoteApi, type InstanceInfo, type PeersApi, type PeerView, type RemoteApi } from "./api";
import { InstancesPage } from "./InstancesPage";
import { createMockPeers } from "./mock";
import { selfTarget, targetsOf } from "./ops";
import { answer, question } from "./signin/again";
import { setSignInApi, type SignInApi } from "./signin/api";
import { createMockSignIn } from "./signin/mock";
import { askPeer, forgetToken, tokenOf } from "./queries";
import { clearRun, runUpdates } from "./update-store";

const at = vi.hoisted(() => ({ search: {} as { add?: true; open?: string; main?: true }, go: vi.fn() }));
vi.mock("@/app/router", () => ({ instancesRoute: { useSearch: () => at.search, useNavigate: () => at.go }, router: { navigate: vi.fn() } }));
vi.mock("@/live/LiveProvider", async (real) => ({ ...(await real<object>()), useTopic: () => {}, useLiveStatus: () => "open" }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const info = (id: string): InstanceInfo => ({ id, name: id, version: "1.5.0", architecture: "amd64", admin: false, mayUpdate: false });
const view = (n: number, access: Partial<PeerView["access"]> = {}): PeerView =>
  ({ peer: { id: `peer_${n}`, instanceId: `inst_${n}`, name: `site ${n}`, url: `https://s${n}.example`, version: "1.5.0", addedAt: "2026-12-01T00:00:00Z", watch: false, state: { known: true, up: true }, history: [], probes: [] }, access: { signedIn: true, as: "a@example.com", scopes: ["instance:read", "project:read"], origin: location.origin, ...access } }) as PeerView;

let el: HTMLDivElement;
let root: Root;
let items: PeerView[];
let one: SignInApi;
let health: ReturnType<typeof vi.fn<RemoteApi["health"]>>;
let get: ReturnType<typeof vi.fn<(t: { url: string }, path: string) => Promise<unknown>>>;
const numberOf = (url: string) => /s(\d+)\./.exec(url)![1]!;
const text = () => document.body.textContent ?? "";
const settle = async () => {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const draw = async () => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}><InstancesPage /></QueryClientProvider>));
  await settle();
};

beforeEach(() => {
  queryClient.clear();
  queryClient.setQueryData(qk.session, { user: { id: "usr_1", role: "admin" } } as never);
  at.search = {};
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  one = createMockSignIn({ latency: 0, list: { enabled: true, self: info("Home"), items: [] } }).api;
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setSignInApi(one);
  for (let i = 1; i <= 10; i++) forgetToken(`peer_${i}`);
  health = vi.fn(async (url: string) => ({ version: "1.5.0", instance: `inst_${numberOf(url)}` }));
  get = vi.fn(async (t: { url: string }, path: string) => (path.endsWith("/alerts") ? { items: [], total: 0, projects: 1, services: 2 } : info(`inst_${numberOf(t.url)}`)));
  setPeersApi({
    list: async () => ({ enabled: true, self: info("Home"), items }),
    origins: async () => [],
    alerts: async () => ({ items: [], total: 0, projects: 0, services: 0 }),
    token: async (id: string) => ({ url: `https://s${id.slice(5)}.example`, instanceId: `inst_${id.slice(5)}`, token: "t", scopes: [], expiresAt: "2099-01-01T00:00:00Z" }),
    check: async (id: string) => items.find((v) => v.peer.id === id)!,
  } as unknown as PeersApi);
  setRemoteApi({ health, get, post: vi.fn() } as unknown as RemoteApi);
  el = document.body.appendChild(document.createElement("div"));
  root = createRoot(el);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setPeersApi(null);
  setRemoteApi(null);
  setSignInApi(null);
  vi.unstubAllGlobals();
});

it("TestOnePeerHangs: nine are drawn while one never answers", async () => {
  items = Array.from({ length: 10 }, (_, i) => view(i + 1));
  health.mockImplementation((url) => (url.includes("//s4.") ? new Promise(() => {}) : Promise.resolve({ version: "1.5.0", instance: `inst_${numberOf(url)}` })));
  await draw();
  expect(text().match(/Running/g)).toHaveLength(10); // nine, and this one
  expect(text().match(/Asking…/g)).toHaveLength(1);
});

it("TestPeerSignedOut: says so, and does not ask again", async () => {
  items = [view(1)];
  get.mockRejectedValue(new ApiError(401, "Sign in first"));
  await draw();
  expect(text()).toContain("Signed out");
  expect(text()).toContain("Sign in again");
  const q = queryClient.getQueryCache().findAll({ queryKey: ["peers-asked"] })[0]!;
  const every = (q.observers[0]!.options.refetchInterval as (q: unknown) => number | false)(q);
  expect(every).toBe(false);
});

it("sends no token to another machine at the same address, or to one too old to say who it is", async () => {
  items = [view(1)];
  health.mockResolvedValue({ version: "1.5.0", instance: "inst_other" });
  expect(await askPeer(items[0]!)).toMatchObject({ state: "changed" });
  health.mockResolvedValue({ version: "0.9.0" });
  expect(await askPeer(items[0]!)).toMatchObject({ state: "old" });
  expect(get).not.toHaveBeenCalled();
});

it("keeps no token for whoever signs in next in this tab", async () => {
  const token = vi.fn(async () => ({ url: "https://s1.example", instanceId: "inst_1", token: "t", scopes: [], expiresAt: "2099-01-01T00:00:00Z" }));
  setPeersApi({ token } as unknown as PeersApi);
  await tokenOf("peer_1");
  await tokenOf("peer_1");
  expect(token).toHaveBeenCalledTimes(1);
  queryClient.clear(); // signed out
  queryClient.setQueryData(qk.session, { user: { id: "usr_2", role: "admin" } } as never);
  await tokenOf("peer_1");
  expect(token).toHaveBeenCalledTimes(2);
});

it("asks every instance again when somebody else is signed in, with the page open", async () => {
  items = [view(1)];
  await draw();
  const before = get.mock.calls.length;
  await act(async () => void queryClient.setQueryData(qk.session, { user: { id: "usr_2", role: "admin" } } as never));
  await settle();
  expect(get.mock.calls.length).toBeGreaterThan(before);
});

it("TestUpdateSelfLast: this instance is the last target, whatever the order on the page", () => {
  const list = { enabled: true, self: info("Home"), items: [view(1), view(2)] };
  expect(targetsOf(list, [{ view: view(2) }, { view: view(1) }], true).map((t) => t.name)).toEqual(["site 2", "site 1", selfTarget(list.self).name]);
  expect(targetsOf(list, [{ view: view(1) }], false).map((t) => t.name)).toEqual(["site 1"]);
});

it("a hostile answer is a card, not a broken page", async () => {
  items = [view(1), view(2)];
  get.mockImplementation(async (t, path) => (numberOf(t.url) === "1" ? (path.endsWith("/alerts") ? { total: 1 } : info("inst_1")) : { id: 7 }));
  await draw();
  expect(text()).toContain("Its answer is not one this page understands");
  expect(text()).toContain("Too old for this page");
});

it("gives no all-clear for instances that did not answer", async () => {
  items = [view(1), view(2)];
  get.mockImplementation(async (t, path) => {
    if (numberOf(t.url) === "2") throw new ApiError(401, "Sign in first");
    return path.endsWith("/alerts") ? { items: [], total: 0, projects: 1, services: 2 } : info("inst_1");
  });
  await draw();
  expect(text()).toContain("Nothing is wrong on the ones that answered. Not known: site 2");
  expect(text()).not.toContain("Nothing that you may see is wrong");
});

it("shows what an older one knows: no alerts, still its state", async () => {
  get.mockImplementation(async (_t, path) => {
    if (path.endsWith("/alerts")) throw new ApiError(404, "Not found");
    return info("inst_1");
  });
  expect(await askPeer(view(1))).toMatchObject({ state: "ok", alertsProblem: "It is too old to list its alerts." });
});

it("asks this server when the browser gets no answer, and says which of the two is cut off", async () => {
  items = [view(1)];
  health.mockRejectedValue(new ApiError(0, "no"));
  expect(await askPeer(items[0]!)).toMatchObject({ state: "blocked" });
  items = [{ ...view(1), peer: { ...view(1).peer, state: { known: true, up: false, problem: "Nothing answers there." } } } as PeerView];
  expect(await askPeer(items[0]!)).toMatchObject({ state: "down", why: "Nothing answers there." });
});

it("asks others without cookies, follows no redirect, and stops at a long answer", async () => {
  const f = vi.fn(async () => new Response("{}", { status: 200 }));
  vi.stubGlobal("fetch", f);
  await ask("https://s1.example", "/v1/instance", { token: "t" });
  expect(f).toHaveBeenCalledWith("https://s1.example/v1/instance", expect.objectContaining({ credentials: "omit", redirect: "error", referrerPolicy: "no-referrer", headers: expect.objectContaining({ Authorization: "Bearer t" }) }));
  f.mockResolvedValue(new Response("x".repeat(2 << 20)));
  await expect(ask("https://s1.example", "/v1/health")).rejects.toMatchObject({ code: "too_big" });
  f.mockResolvedValue(new Response("<html>Sign in</html>"));
  await expect(ask("https://s1.example", "/v1/health")).rejects.toMatchObject({ code: "not_kild" });
});

it("offers no update on any card while a run goes on, and says which one is at it", async () => {
  items = [view(1), view(2)];
  get.mockImplementation(async (t, path) =>
    path.endsWith("/alerts") ? { items: [], total: 0, projects: 1, services: 2 } : path.includes("doctor") ? { checks: [] } : { ...info(`inst_${numberOf(t.url)}`), admin: true, mayUpdate: true, update: { latest: "1.6.0", available: true, ready: true } },
  );
  await draw();
  const cards = () => document.querySelector('[aria-label="Instances"]')!.textContent!;
  expect(cards().match(/Update to 1\.6\.0/g)).toHaveLength(2);
  let fail!: (e: Error) => void;
  const target = (n: number) => ({ id: `peer_${n}`, name: `site ${n}`, check: () => new Promise<never>((_, no) => (fail = no)), status: vi.fn(), apply: vi.fn() });
  let run!: Promise<unknown>;
  await act(async () => void (run = runUpdates([target(1), target(2)], { wait: 1000, every: 1 })));
  expect(cards()).not.toContain("Update to");
  expect(cards().match(/Updating/g)).toHaveLength(1);
  await act(async () => (fail(new Error("gone")), void (await run)));
  expect(cards().match(/Update to 1\.6\.0/g)).toHaveLength(2);
  clearRun();
});

it("keeps the cards closed until the password was entered, for whoever came in through the main instance", async () => {
  items = [view(1)];
  const token = vi.fn<PeersApi["token"]>(async () => Promise.reject(new ApiError(403, "Enter your password for this instance first", "", "confirm_password")));
  setPeersApi({ list: async () => ({ enabled: true, self: info("Home"), items }), origins: async () => [], alerts: async () => ({ items: [], total: 0, projects: 0, services: 0 }), token } as unknown as PeersApi);
  await draw();
  expect(text()).toContain("Locked");
  expect(health).not.toHaveBeenCalled(); // nobody else is asked for it
  token.mockResolvedValue({ url: "https://s1.example", instanceId: "inst_1", token: "t", scopes: [], expiresAt: "2099-01-01T00:00:00Z" });
  const enter = [...document.querySelectorAll("button")].find((b) => b.textContent === "Enter password")!;
  await act(async () => enter.click());
  expect(question.get()).not.toBe(0);
  await act(async () => answer(true));
  await settle();
  expect(text()).not.toContain("Locked");
  expect(text().match(/Running/g)).toHaveLength(2);
});

it("another Kild cannot make this page ask for the password", async () => {
  get.mockRejectedValue(new ApiError(403, "Enter your password", "", "confirm_password"));
  expect(await askPeer(view(1))).toMatchObject({ state: "down" });
});

it("marks the main instance and the ones that use this sign-in, and keeps the switch when the page is off", async () => {
  items = [{ ...view(1), main: true }, { ...view(2), signIn: "on" }, { ...view(3), signIn: "offered" }] as PeerView[];
  await draw();
  const cards = [...document.querySelectorAll('[aria-label="Instances"] > li')].map((c) => c.textContent!);
  expect(cards.map((c) => [/Main/.test(c), /Uses this sign-in/.test(c)])).toEqual([[false, false], [true, false], [false, true], [false, false]]);

  setSignInApi({ ...one, main: async () => ({ state: "on", name: "Frankfurt", url: "https://f.example", connected: 1, sessions: 1, made: 0, accesses: 0, admins: "confirm", you: false }) } as SignInApi);
  setPeersApi({ list: async () => ({ enabled: false, self: info("Home"), items }), origins: async () => [], alerts: async () => ({ items: [], total: 0, projects: 0, services: 0 }) } as unknown as PeersApi);
  await act(async () => void queryClient.invalidateQueries());
  await settle();
  expect(text()).toContain("The Instances page is turned off");
  expect(text()).toContain("People sign in here with accounts of Frankfurt");
  expect(document.querySelector("[role=switch]")?.getAttribute("aria-checked")).toBe("true");
});

it("draws the mock's every state", async () => {
  const m = createMockPeers({ latency: 0 });
  setPeersApi(m.here);
  setRemoteApi(m.there);
  await draw();
  await settle();
  for (const word of ["2 alerts", "Not signed in", "Signed out", "This browser may not ask it", "Another Kild answers there", "Too old for this page", "No answer since", "Who may see this one", "Checkout answers with 502"]) expect(text()).toContain(word);
});
