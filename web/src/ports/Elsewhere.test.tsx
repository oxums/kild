// The popup of a port that nobody gets to, with several servers: the two
// buttons, what stands in for them, and what a click does.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import type { EnvironmentView, RoutePort } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { NotReachable } from "@/forms/widgets/NotReachable";
import { setPlacementApi, type PlacementApi } from "@/nodes/placement-api";
import { ConfirmHost } from "@/ui/confirm";
import { setPortsApi, type PortServer, type PortServers, type PortsApi, type PortSwitch } from "./api";
import { withSwitch } from "./logic";
import { applySwitch, switchTo, tellSwitch } from "./ops";
import { portMenu } from "./menu";

vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn() }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const of = { envId: "env_1", resourceId: "res_1", kind: "tcp" as const, port: 25565 };
const PORT: RoutePort = { kind: "tcp", port: 25565, state: "proxied", message: "It leads to Cloudflare.", endpoints: 1, connections: 0, active: 0, refused: 0, router: "caddy", checkedAt: "2026-01-01T00:00:00Z" };
const s = (id: string, rest: Partial<PortServer> = {}): PortServer => ({ id, name: id, state: "reached", usable: true, current: false, runsHere: false, direct: true, address: `${id}.example.com:25565`, ...rest });
const HERE = s("server", { state: "not_reached", usable: false, current: true, runsHere: true, reason: "The name leads to Cloudflare" });
const BERLIN = s("berlin", { delayMs: 6 });
const SW: PortSwitch = { id: "psw_1", environmentId: "env_1", resourceId: "res_1", kind: "tcp", port: 25565, to: "berlin", toName: "berlin", state: "moving", message: "game starts on berlin", startedAt: "2026-01-01T00:00:00Z", deploymentId: "dep_1" };
const answer = (...items: PortServer[]): PortServers => ({ items, running: true });

const servers = vi.fn<PortsApi["servers"]>();
const switchPort = vi.fn<PortsApi["switchTo"]>();
const stageUpdate = vi.fn();
const onVia = vi.fn();
const options = vi.fn<PlacementApi["options"]>();
const view = () => queryClient.getQueryData<EnvironmentView>(qk.env("env_1"))!;

let el: HTMLDivElement;
let root: Root;
beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  servers.mockReset().mockResolvedValue(answer(BERLIN, s("rome"), HERE));
  switchPort.mockReset();
  onVia.mockReset();
  stageUpdate.mockReset().mockResolvedValue({ id: "cs", changes: [] });
  options.mockReset().mockResolvedValue({ on: true, strategy: "spread", nodes: [{ id: "server", name: "server", usable: true }, { id: "berlin", name: "berlin", region: "eu", usable: true }], regions: [] });
  setApi({ stageUpdate, settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setPortsApi({ servers, switchTo: switchPort });
  setPlacementApi({ options } as unknown as PlacementApi);
  queryClient.setQueryData(qk.session, { user: { id: "u", role: "owner" }, setupComplete: true } as never);
  queryClient.setQueryData(qk.env("env_1"), { environment: { id: "env_1" }, changeset: { changes: [] }, resources: [{ id: "res_1", name: "game", config: { domains: [{ kind: "tcp", host: "h", port: 1, publicPort: 25565 }] } }] } as unknown as EnvironmentView);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  queryClient.clear();
  setPortsApi(null);
  setPlacementApi(null);
  vi.unstubAllGlobals();
});

const settle = async () => {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const show = async (more: Partial<Parameters<typeof NotReachable>[0]> = {}) => {
  await act(async () =>
    root.render(
      <QueryClientProvider client={queryClient}>
        <NotReachable at="tcp.example.com:25565" name="tcp.example.com" port={PORT} word="Not reachable" tone="problem" open onOpenChange={() => {}} of={of} service="game" onVia={onVia} {...more} />
        <ConfirmHost />
      </QueryClientProvider>,
    ),
  );
  await settle();
};
const text = () => document.body.textContent ?? "";
const button = (name: RegExp | string) => [...document.querySelectorAll<HTMLButtonElement>("button")].find((b) => { const n = (b.getAttribute("aria-label") ?? b.textContent ?? "").trim(); return typeof name === "string" ? n === name : name.test(n); });
const press = async (name: RegExp | string) => {
  const b = button(name);
  if (!b) throw new Error(`no button ${name} in: ${text()}`);
  await act(async () => b.click());
  await settle();
};

it("keeps both buttons in place while it tries the servers", async () => {
  servers.mockReturnValue(new Promise(() => {}));
  await show();
  expect(text()).toContain("Trying your servers from outside");
  expect([button(/^Proxy through/)!.disabled, button(/^Switch to/)!.disabled]).toEqual([true, true]);
  expect(button("Proxy through another server")).toBeUndefined();
});

it("opens the port on the first server with one click, and offers the way back", async () => {
  await show();
  expect(servers).toHaveBeenCalledWith("res_1", "tcp", 25565, undefined);
  await press(/^Proxy through berlin\. It keeps running where it is/);
  expect(stageUpdate.mock.calls[0]![2].config.domains).toEqual([{ kind: "tcp", host: "h", port: 1, publicPort: 25565, via: "berlin" }]);
  expect(onVia).toHaveBeenCalledWith("berlin");
  await show({ via: "berlin", word: "Starting", tone: "wait", port: { ...PORT, state: "starting", via: "berlin", viaName: "berlin" } });
  expect(text()).toContain("Opening the port");
  await show({ via: "berlin", word: "Open", tone: "ok", port: { ...PORT, state: "listening", via: "berlin", viaName: "berlin" } });
  expect(text()).toContain("People can connect now");
  expect(text()).toContain("They come in through berlin.");
  await press("Open here again");
  expect(text()).toContain("The name leads to Cloudflare. Nobody can connect from then on.");
  await press("Open it here");
  expect(onVia).toHaveBeenLastCalledWith("server");
});

it("says when the port waits with other changes", async () => {
  await show({ via: "berlin", staged: true });
  expect(text()).toContain("Waits for your next deploy");
  expect(button(/^Proxy through/)).toBeUndefined();
});

it("asks with the server's words before it switches, and shows how far it is", async () => {
  switchPort.mockRejectedValueOnce(new ApiError(428, "Confirmation required", "game starts on berlin. People who are connected are cut off once. Repeat the request with ?confirm=true.", "confirmation_required")).mockResolvedValueOnce(SW);
  await show();
  await press(/^Switch to berlin/);
  expect(text()).toContain("Run game on berlin?");
  expect(text()).toContain("cut off once.");
  expect(text()).not.toContain("confirm=true");
  await press("Switch to berlin");
  expect(switchPort.mock.calls.map((c) => c.slice(3))).toEqual([["berlin", false], ["berlin", true]]);
  expect(view().resources[0]!.portSwitch?.state).toBe("moving");

  await show({ moving: SW, word: "Moving to berlin", tone: "wait" });
  expect(text()).toContain("Switching to berlin");
  expect(text()).toContain("game starts on berlin");
  expect(button("Show")).toBeTruthy();

  act(() => tellSwitch({ ...SW, state: "done", message: "game runs on berlin now." }));
  queryClient.setQueryData(qk.env("env_1"), withSwitch(view(), { ...SW, state: "done" }));
  await show({ via: "berlin", word: "Open", tone: "ok", port: { ...PORT, state: "listening", via: "berlin", viaName: "berlin" } });
  expect(text()).toContain("They come in at berlin, where it runs.");
  expect(button("Open here again")).toBeUndefined(); // it does not run here any more
  act(() => applySwitch(SW)); // the answer that it began comes after its end
  expect(view().resources[0]!.portSwitch).toBeUndefined();
});

it("has no Switch when the service runs on the only other server", async () => {
  servers.mockResolvedValue(answer(s("berlin", { runsHere: true }), { ...HERE, runsHere: false }));
  await show();
  expect(button(/^Proxy through berlin\. It runs there already/)!.disabled).toBe(false);
  await vi.waitFor(async () => { // it leaves with a frame
    await settle();
    expect(button(/^Switch to/)).toBeUndefined();
  });
  const menu = portMenu({ of, d: { kind: "tcp", host: "h", port: 1, publicPort: 25565 }, port: PORT, service: "game", readOnly: false, onVia });
  expect(menu.map((e) => "disabled" in e && e.disabled)).toEqual([false, "There is no other server for it"]);
});

it("closes while a server is tried, and not under a question", async () => {
  const onOpenChange = vi.fn();
  const esc = () => act(async () => void document.activeElement!.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true })));
  switchPort.mockRejectedValueOnce(new ApiError(428, "Confirmation required", "game starts on berlin.", "confirmation_required"));
  await show({ onOpenChange });
  await press(/^Switch to berlin/);
  await esc();
  expect(onOpenChange).not.toHaveBeenCalled();
  await settle();
  switchPort.mockReturnValueOnce(new Promise(() => {}));
  await press(/^Switch to berlin/);
  await esc();
  expect(onOpenChange).toHaveBeenCalledWith(false);
});

it("starts on Cancel when somebody types elsewhere by the time it asks", async () => {
  switchPort.mockImplementation(async () => {
    field.focus();
    throw new ApiError(428, "Confirmation required", "game starts on berlin.", "confirmation_required");
  });
  const field = document.createElement("input");
  document.body.append(field);
  await show({ open: false });
  void switchTo(of, BERLIN, "game");
  await vi.waitFor(async () => { // the focus moves with a frame
    await settle();
    expect(document.activeElement!.textContent).toBe("Cancel");
  });
  await press("Cancel");
  field.remove();
});

it("tries a server again from the menu that failed before", async () => {
  const no = s("berlin", { region: "eu", state: "not_reached", usable: false, reason: "Nobody got to it" });
  servers.mockResolvedValue(answer(HERE, no));
  await show();
  const menu = portMenu({ of, d: { kind: "tcp", host: "h", port: 1, publicPort: 25565 }, port: PORT, service: "game", readOnly: false, onVia });
  const rows = menu.flatMap((e) => (e.kind === "submenu" ? e.items.filter((i) => i.kind === "item") : []));
  expect(rows.map((i) => [i.label, i.disabled])).toEqual([["berlin · eu · try again", false], ["berlin · eu · try again", false]]);
  servers.mockResolvedValue(answer({ ...no, state: "reached", usable: true }, HERE));
  rows[0]!.onSelect();
  await settle();
  expect(servers).toHaveBeenLastCalledWith("res_1", "tcp", 25565, true);
  expect(onVia).toHaveBeenCalledWith("berlin");
});

it("does nothing when the question is answered with no", async () => {
  switchPort.mockRejectedValueOnce(new ApiError(428, "Confirmation required", "game starts on berlin.", "confirmation_required"));
  await show();
  await press(/^Switch to berlin/);
  await press("Cancel");
  expect(switchPort).toHaveBeenCalledTimes(1);
  expect(view().resources[0]!.portSwitch).toBeUndefined();
});

it("says of each server why it cannot take the port, with the command", async () => {
  servers.mockResolvedValue(answer(s("attic", { state: "offline", usable: false, reason: "attic is not connected to Kild now", fix: "Look at what it says", command: "kild nodes show attic" }), HERE));
  await show();
  expect(text()).toContain("No other server can take it");
  expect(text()).toContain("attic is not connected to Kild now");
  expect(text()).toContain("kild nodes show attic");
  expect(text()).toContain("point the name at this server");
  await press("Try again");
  expect(servers).toHaveBeenLastCalledWith("res_1", "tcp", 25565, true);
});

it("says that it could not ask, and asks again", async () => {
  servers.mockRejectedValueOnce(new ApiError(502, "No answer", "The server did not answer. Try again.", "unavailable"));
  await show();
  expect(text()).toContain("Could not try your servers.");
  await press("Try again");
  expect(button(/^Proxy through berlin/)).toBeTruthy();
});

it("has one new line with one machine, and tries nothing", async () => {
  options.mockResolvedValue({ on: false, strategy: "spread", nodes: [], regions: [] });
  await show();
  expect(servers).not.toHaveBeenCalled();
  expect(button(/^(Proxy through|Switch to)/)).toBeUndefined();
  expect(text()).toMatch(/server/i);
  expect(button("Add a server")).toBeTruthy();
});

it("can be read and not pressed by who may not edit", async () => {
  await show({ blocked: "Read only" });
  expect(button(/^Proxy through berlin/)!.disabled).toBe(true);
  expect(button(/^Switch to berlin/)!.disabled).toBe(true);
});

it("offers no server in the port's menu that only builds images", async () => {
  options.mockResolvedValue({ on: true, strategy: "spread", nodes: [{ id: "forge", name: "forge", usable: false, reason: "It only builds images", noPorts: true }], regions: [] });
  await show({ open: false });
  const menu = portMenu({ of, d: { kind: "tcp", host: "h", port: 1, publicPort: 25565 }, port: PORT, service: "game", readOnly: false, onVia });
  expect(menu.flatMap((e) => (e.kind === "submenu" ? e.items.map((i) => (i.kind === "item" ? i.disabled : "")) : []))).toEqual(["It carries no ports of others", "It only builds images"]);
});

it("has both in the port's menu, with the servers nobody tried yet", async () => {
  const d = { kind: "tcp" as const, host: "h", port: 1, publicPort: 25565 };
  const menu = (more = {}) => portMenu({ of, d, port: PORT, service: "game", readOnly: false, onVia, ...more }).map((e) => ("label" in e ? [e.label, "disabled" in e ? e.disabled : undefined, "items" in e ? e.items.map((i) => ("label" in i ? i.label : "")) : []] : []));
  expect(menu()).toEqual([]); // nobody knows yet that there are several
  await show({ open: false });
  expect(menu()).toEqual([["Proxy through", false, ["berlin · eu"]], ["Switch to", false, ["server", "berlin · eu"]]]);
  expect(menu({ readOnly: "Read only" })[0]![1]).toBe("Read only");
  expect(menu({ moving: SW }).map((e) => e[0])).toEqual(["Proxy through", "Switch to", "Show the switch"]);
  expect(menu({ d: { ...d, via: "berlin" } }).map((e) => [e[0], e[2]])).toEqual([["Proxy through", []], ["Switch to", ["server", "berlin · eu"]], ["Open here again", []]]);
  expect(menu({ port: undefined })[1]![1]).toContain("It does not run now");
});
