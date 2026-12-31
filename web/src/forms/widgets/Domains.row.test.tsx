// The second line of an address row: the state in plain words, whole, with its
// reason and what to do about it one click away; the port of a long address.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import type { AppliedDomain, PublicDomain, RouteError, RoutePort } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { setPublishingApi, type PublishingApi } from "@/publishing/api";
import { setTcpHttpApi, type TcpHttpApi } from "@/tcphttp/api";
import { closeContextMenu, ContextMenuHost } from "@/ui/context-menu";
import { Domains } from "./Domains";
import { setLocalCaApi } from "./local-ca";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const WHY = "The router listens on TCP port 16869, but the app refused the last connection.";
const TCP: PublicDomain = { kind: "tcp", host: "tcp.example.com", port: 25565, publicPort: 16869 };
const port = (state: RoutePort["state"], message = WHY): RoutePort => ({ kind: "tcp", port: 16869, state, message, endpoints: 1, connections: 0, active: 0, refused: 0, router: "caddy", checkedAt: "2026-01-01T00:00:00Z" });
const testPort = vi.fn(async () => ({ kind: "tcp", port: 16869, state: "refusing", message: WHY, checks: [], at: "2026-01-01T00:00:00Z" }));

let el: HTMLDivElement;
let root: Root;
beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  setApi({ testPort, checkDomainDns: async () => ({ ready: false, message: "No record yet." }), environmentView: async () => ({ environment: { id: "env_1", projectId: "p" }, resources: [], changeset: { changes: [] } }), settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setTcpHttpApi({ list: async () => [] } as unknown as TcpHttpApi);
  setPublishingApi({ get: async () => ({ via: "router", sandboxVia: "router", exposureOnly: true, publishers: [] }) } as unknown as PublishingApi);
  setLocalCaApi({ get: async () => ({ available: false, certificateUrl: "", internalSuffixes: [], allInternal: false, plainHttpSuffixes: [], sha256: "" }) });
  vi.stubGlobal("fetch", async () => new Response(null));
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  Element.prototype.scrollIntoView ??= () => {};
});
afterEach(() => {
  act(() => {
    closeContextMenu();
    root.unmount();
  });
  el.remove();
  for (const set of [setTcpHttpApi, setPublishingApi, setLocalCaApi]) set(null);
  queryClient.clear();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

const settle = async () => {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const show = async (value: PublicDomain[], ports?: RoutePort[], errors?: RouteError[], applied?: AppliedDomain[]) => {
  await act(async () =>
    root.render(
      <QueryClientProvider client={queryClient}>
        <Domains value={value} onChange={() => {}} serviceName="mc" servicePort={8080} envId="env_1" resourceId="res_1" routePorts={ports} routeErrors={errors} applied={applied} />
        <ContextMenuHost />
      </QueryClientProvider>,
    ),
  );
  await settle();
  return el.querySelector("li")!;
};
const button = (name: string) => [...el.querySelectorAll<HTMLElement>("li button")].find((b) => b.textContent === name || b.getAttribute("aria-label") === name);
const click = async (b: HTMLElement) => {
  await act(async () => b.click());
  await settle();
};
const menu = async () => {
  await click(button("More")!);
  return [...document.querySelectorAll<HTMLElement>("[data-k-menu] [role^=menuitem]")].map((m) => m.textContent);
};

describe("the state of a port", () => {
  it.each([
    ["listening", "Open"],
    ["no_replica", "No replica running"],
    ["asleep", "Asleep"],
    ["starting", "Starting"],
    ["refusing", "Not answering"],
  ] as const)("%s reads “%s”, and a click opens the test", async (state, word) => {
    await show([TCP], [port(state)]);
    const b = button(word)!;
    expect(b.getAttribute("aria-expanded")).toBe("false");
    await click(b);
    expect(testPort).toHaveBeenCalledWith("res_1", "tcp", 16869);
    expect(b.getAttribute("aria-expanded")).toBe("true");
    await click(b);
    expect(b.getAttribute("aria-expanded")).toBe("false");
  });

  it("not in a running deployment", async () => {
    await show([TCP], []);
    expect(button("Not deployed")).toBeTruthy();
  });

  it("not saved", async () => {
    const li = await show([{ kind: "tcp", host: "tcp.example.com", port: 1 }], []);
    expect(li.textContent).toContain("Not saved yet");
    expect(button("Not saved yet")).toBeUndefined(); // nothing to test
    expect(button("Copy address")).toBeUndefined(); // no address to copy
  });

  it.each([
    [true, "listening", "Closes on deploy"],
    [true, "closed", "Only over HTTPS"],
    [false, "closed", "Opens on deploy"],
    [true, "proxied", "Closes on deploy"],
  ] as const)("closed %s while it is %s reads “%s”", async (closed, state, word) => {
    const li = await show([{ ...TCP, ...(closed && { closed }) }], [port(state)]);
    expect(button(word)).toBeTruthy();
    expect(li.querySelector("p")).toBeNull();
    expect(await menu()).not.toContain("Copy error details");
    expect(document.querySelector("[data-k-menu]")!.textContent).toMatch(new RegExp(`^${word}`));
  });

  it("says in full why a port can't open", async () => {
    const li = await show([TCP], [port("error", "TCP port 16869 is in use by nginx. Stop it: sudo systemctl stop nginx.")]);
    expect(button("Not open")).toBeTruthy();
    expect(li.querySelector("p")!.textContent).toBe("TCP port 16869 is in use by nginx. Stop it: sudo systemctl stop nginx.");
  });
});

it("says why nobody gets to a port on another server, beside the address people use there", async () => {
  const why = "berlin does not answer. The port works again by itself when it is back.";
  const li = await show([{ ...TCP, via: "nd_1" }], [{ ...port("unreachable", why), via: "nd_1", viaName: "berlin", address: "203.0.113.7:16869" }]);
  expect(button("Not reachable")).toBeTruthy();
  expect(li.textContent).toContain("203.0.113.7:16869");
  expect(li.textContent).toContain("via berlin");
  expect(li.textContent).not.toContain("tcp.example.com");
  expect(li.textContent).not.toContain(why); // its popup says it
  expect(await menu()).toContain("Copy error details");
  act(closeContextMenu);
  await click(button("Not reachable")!);
  expect(document.querySelector("[role=dialog]")!.textContent).toContain(why);
});

it("tells a web address that is only staged from one that is deployed", async () => {
  const web = [{ kind: "generated" as const, host: "mc.apps.example.com" }];
  let li = await show(web, [], [], web);
  expect(li.textContent).not.toContain("Not deployed");
  li = await show(web, [], [], []);
  expect(li.textContent).toContain("Not deployed");
  expect(li.querySelector('[aria-label="Serving"]')).toBeNull();
});

it("says why nobody can connect by a port's name in a popup, and nowhere else", async () => {
  const at = (rest: Partial<RoutePort>, d = TCP) => show([d], [{ ...port("proxied", "The whole story."), appState: "starting", ...rest }]);
  const popup = () => document.querySelector("[role=dialog]");
  const li = await at({});
  expect(li.textContent).not.toContain("The whole story.");
  await click(button("Not reachable")!);
  expect(popup()!.textContent).toContain("point the name at this server");
  expect(popup()!.textContent).toContain("The app is still starting");
  await click([...popup()!.querySelectorAll("button")].find((b) => b.textContent === "Test")!);
  expect(popup()).toBeNull();
  expect(testPort).toHaveBeenCalledWith("res_1", "tcp", 16869);

  await at({ nameShared: true });
  expect(await menu()).toContain("Why, and how to fix it");
  await click([...document.querySelectorAll<HTMLElement>("[data-k-menu] [role^=menuitem]")].find((m) => m.textContent === "Why, and how to fix it")!);
  await act(async () => new Promise((r) => setTimeout(r, 200))); // the menu closes first
  expect(popup()!.textContent).toContain("a name of their own");
  await show([TCP], [port("listening")]); // fixed meanwhile: it says so to who looks at it
  expect(popup()!.textContent).toContain("People can connect now");
  await click(button("Open")!);
  expect(popup()).toBeNull();

  await at({ kind: "udp" }, { ...TCP, kind: "udp" });
  expect(popup()).toBeNull(); // not again by itself
  await click(button("Not reachable")!);
  expect(popup()!.textContent).not.toContain("HTTP address");
});

it("says while adding or editing a port that its name would lead into a tunnel", async () => {
  setPublishingApi({ get: async () => ({ via: "router", sandboxVia: "router", exposureOnly: true, publishers: [{ via: "cf", kind: "cf", name: "Cloudflare", enabled: true, base: "example.com" }] }) } as unknown as PublishingApi);
  const edit = async () => {
    await click(button("More")!);
    await click([...document.querySelectorAll<HTMLElement>("[data-k-menu] [role^=menuitem]")].find((m) => m.textContent === "Edit…")!);
    await act(async () => new Promise((r) => setTimeout(r, 200))); // the menu closes first, then edits
  };
  const note = "tcp.example.com leads into Cloudflare, which carries websites only";
  await show([TCP], []);
  await edit();
  expect(el.textContent).toContain(note);
  await click(button("Cancel")!);
  await show([TCP], [port("listening")]); // the server looked: a record of its own leads here
  await edit();
  expect(el.textContent).not.toContain(note);
  await click(button("Cancel")!);
  await show([{ ...TCP, closed: true }], []); // nobody connects to a closed port by its name
  await edit();
  expect(el.textContent).not.toContain(note);
  await click(button("Cancel")!);
  await show([TCP], [port("closed")]); // it opens on deploy, and nobody has looked where its name leads
  await edit();
  expect(el.textContent).toContain(note);
});

describe("a web domain", () => {
  it("says in full why it isn't served", async () => {
    const li = await show([{ kind: "generated", host: "mc.example.com", targetPort: 9000 }], [], [{ kind: "http", port: 9000, message: "Port 9000 is not one of the service's ports." }]);
    expect(li.textContent).toContain("Not served");
    expect(li.querySelector("p")!.textContent).toBe("Port 9000 is not one of the service's ports.");
  });

  it("opens its DNS records from the row and from its menu", async () => {
    const li = await show([{ kind: "custom", host: "map.example.com" }]);
    expect(li.textContent).toContain("Waiting for DNS");
    await click(button("DNS records")!);
    expect(li.textContent).toContain("CNAME");
    await click(button("DNS records")!);
    expect(await menu()).toContain("DNS records");
  });
});

it("keeps the port of a long address out of the part that is cut", async () => {
  const li = await show([{ ...TCP, host: `${"a".repeat(60)}.example.com` }], [port("listening")]);
  const cut = li.querySelector(".truncate")!;
  expect(cut.textContent).not.toContain("16869");
  expect(cut.nextElementSibling!.textContent).toBe(":16869");
  expect(cut.parentElement!.title).toBe(`${"a".repeat(60)}.example.com:16869`);
});

it("has every action in More, with what is wrong on top", async () => {
  await show([TCP], [port("refusing")]);
  expect(await menu()).toEqual(["Copy address", "Test connection", "Copy error details", "Make an HTTP address…", "PROXY protocol", "Share…", "Access…", "Edit…", "Delete…"]);
  expect(document.querySelector("[data-k-menu]")!.textContent).toMatch(/^Not answering/);
});
