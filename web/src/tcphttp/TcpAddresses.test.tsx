// The TCP addresses of a port's row (docs/31), through the Domains field:
// which rows have the button, and each flow of its popover.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { accessApi } from "@/access/api";
import { ApiError, setApi, type KildApi } from "@/api/api";
import type { PublicDomain } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { Domains } from "@/forms/widgets/Domains";
import { setLocalCaApi } from "@/forms/widgets/local-ca";
import type { TcpAddressDetail, TcpClient } from "@/gen/api/types.gen";
import { setPanel } from "@/panel/panel-store";
import { setPublishingApi, type PublishingApi } from "@/publishing/api";
import { confirm } from "@/ui/confirm";
import { closeContextMenu, ContextMenuHost } from "@/ui/context-menu";
import { toast } from "@/ui/toast";
import { setTcpHttpApi, type TcpHttpApi } from "./api";

vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/ui/toast", () => ({ toast: vi.fn() }));
const live = vi.hoisted(() => new Set<{ topic: string; on: (ev: object) => void }>());
vi.mock("@/live/LiveProvider", async (real) => {
  const { useEffect } = await import("react");
  const useTopic = (topic: string | null, on?: (ev: object) => void) =>
    useEffect(() => {
      if (!topic || !on) return;
      const sub = { topic, on };
      live.add(sub);
      return () => void live.delete(sub);
    });
  return { ...(await real<object>()), useTopic };
});
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn() }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const address = (id: string, rest: Partial<TcpAddressDetail> = {}): TcpAddressDetail => ({
  id, projectId: "p", environmentId: "env_1", resourceId: "res_1", service: "db", publicPort: 23000, port: 5432, form: "host", host: `${id}.example.com`, why: "a wildcard covers *.example.com",
  url: `https://${id}.example.com`, command: `kild-tcp https://${id}.example.com`, disabled: false, serving: true, signIn: true, open: 0, clients: [], connections: 0, bytesIn: 0, bytesOut: 0, createdAt: "2026-01-01T00:00:00Z", ...rest,
});
const TCP: PublicDomain = { kind: "tcp", host: "h", port: 5432, publicPort: 23000 };
const DOWNLOADS: TcpClient = { version: "1.0.0", items: [{ os: "windows", arch: "amd64", url: "https://dl.example.com/win" }, { os: "linux", arch: "amd64", url: "https://dl.example.com/linux" }] };

let el: HTMLDivElement;
let root: Root;
let list: TcpAddressDetail[];
let canDeploy: boolean;
let kind: string;
let applied: PublicDomain[];
let downloads: TcpClient;
const writeText = vi.fn<(s: string) => Promise<void>>(async () => {});
const api = {
  list: vi.fn(async () => structuredClone(list)),
  get: vi.fn(async (id: string) => structuredClone(list.find((a) => a.id === id)!)),
  create: vi.fn<TcpHttpApi["create"]>(),
  update: vi.fn<TcpHttpApi["update"]>(),
  revoke: vi.fn<TcpHttpApi["revoke"]>(),
  client: vi.fn(async () => downloads),
};

beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  list = [];
  canDeploy = true;
  kind = "service";
  applied = [TCP];
  downloads = DOWNLOADS;
  api.list.mockImplementation(async () => structuredClone(list));
  api.create.mockImplementation(async (_, b) => (list = [address("new", { note: b.note }), ...list])[0]!);
  api.update.mockImplementation(async (id, b) => (list = list.map((a) => (a.id === id ? { ...a, ...b } : a))).find((a) => a.id === id)!);
  api.revoke.mockImplementation(async (id) => void (list = list.filter((a) => a.id !== id)));
  setTcpHttpApi(api);
  const environmentView = async () => ({ environment: { id: "env_1", projectId: "p" }, resources: [{ id: "res_1", name: "db", kind, config: { domains: applied } }], changeset: { changes: [] } });
  setApi({ environmentView, projects: async () => ({ projects: [{ id: "p", workspaceId: "w" }] }), settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  vi.spyOn(accessApi, "view").mockImplementation(async () => ({ canDeploy, policy: { protected: true } }) as never);
  setPublishingApi({ get: async () => ({ via: "router", sandboxVia: "router", exposureOnly: true, publishers: [] }) } as unknown as PublishingApi);
  setLocalCaApi({ get: async () => ({ available: false, certificateUrl: "", internalSuffixes: [], allInternal: false, plainHttpSuffixes: [], sha256: "" }) });
  vi.stubGlobal("fetch", async () => new Response(null));
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
  Object.defineProperty(navigator, "userAgent", { configurable: true, value: "Mozilla/5.0 (Windows NT 10.0; Win64; x64)" });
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
  Reflect.deleteProperty(navigator, "userAgent");
  Reflect.deleteProperty(navigator, "clipboard");
});

const changed = vi.fn();
const settle = async () => {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const show = async (value: PublicDomain[]) => {
  await act(async () =>
    root.render(
      <QueryClientProvider client={queryClient}>
        <Domains value={value} onChange={changed} serviceName="db" envId="env_1" resourceId="res_1" />
        <ContextMenuHost />
      </QueryClientProvider>,
    ),
  );
  await settle();
};
/** Text as shown: SwapLabel's hidden sizers left out. */
const text = (n: Element) => {
  const c = n.cloneNode(true) as Element;
  c.querySelectorAll("[aria-hidden]").forEach((x) => x.remove());
  return c.textContent!.trim();
};
const all = (sel: string, name: string) => [...document.querySelectorAll<HTMLElement>(sel)].filter((b) => b.getAttribute("aria-label")?.startsWith(name) || text(b).startsWith(name));
const button = (name: string, within = "") => all(`${within} button`, name)[0]!;
const click = async (b: HTMLElement) => {
  await act(async () => b.click());
  await settle();
};
const popup = () => document.querySelector<HTMLElement>("[role=dialog]")!;
const openWith = async (...a: TcpAddressDetail[]) => {
  list = a;
  await show([TCP]);
  await click(button(a.length ? `${a.length} HTTP` : "Make an HTTP address"));
};
const type = async (input: HTMLInputElement, v: string) => {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, v);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
};
const menu = async (on: Element) => {
  await act(async () => void on.dispatchEvent(new MouseEvent("contextmenu", { bubbles: true, cancelable: true, clientX: 5, clientY: 5 })));
  await settle();
  return [...document.querySelectorAll<HTMLElement>("[data-k-menu] [role^=menuitem]")];
};

/** An action of the first address's More menu. */
const more = async (name: string) => {
  await click((await menu(popup().querySelector("li > div")!)).find((m) => m.textContent === name)!);
  await act(async () => new Promise((r) => setTimeout(r, 300))); // the chosen row blinks before it runs
  await settle();
};

describe("the button on a port's row", () => {
  it("is on TCP ports only", async () => {
    await show([TCP, { kind: "udp", host: "h", port: 53, publicPort: 23001 }, { kind: "custom", host: "a.example.com" }]);
    expect(all("button", "Make an HTTP address")).toHaveLength(1);
    expect(button("Make an HTTP address").closest("li")!.textContent).toContain("23000");
  });

  it("counts the port's own addresses", async () => {
    list = [address("a"), address("b"), address("c", { publicPort: 23002 }), address("d", { resourceId: "res_2" })];
    await show([TCP, { ...TCP, port: 1, publicPort: 23002 }]);
    expect(all("li button", "2 HTTP addresses")).toHaveLength(1);
    expect(all("li button", "1 HTTP address")).toHaveLength(1);
  });

  it("doesn't open for a staged or unsaved port, and says why", async () => {
    applied = [];
    await show([TCP, { kind: "tcp", host: "h", port: 1 }]);
    const [staged, unsaved] = all("button", "Make an HTTP address");
    expect(staged!.getAttribute("aria-label")).toContain("only staged");
    expect(unsaved!.getAttribute("aria-label")).toContain("Save and deploy this port first");
    await click(staged!);
    expect(popup()).toBeNull();
  });

  it("is in the row's menu too, never on UDP", async () => {
    await show([TCP, { kind: "udp", host: "h", port: 53, publicPort: 23001 }]);
    const [tcp, udp] = [...el.querySelectorAll("li")];
    expect((await menu(udp!)).some((m) => m.textContent!.includes("HTTP address"))).toBe(false);
    const item = (await menu(tcp!)).find((m) => m.textContent!.includes("Make an HTTP address"))!;
    await click(item);
    await act(async () => new Promise((r) => setTimeout(r, 300))); // the chosen row blinks before it runs
    expect(popup().textContent).toContain("HTTP addresses for port 23000");
  });

  it("leaves a way to revoke the addresses of a removed port", async () => {
    list = [address("a", { publicPort: 9, serving: false })];
    await show([TCP]);
    await click(button("1 HTTP address of removed ports"));
    expect(popup().textContent).toContain("Port 9");
    expect(popup().textContent).toContain("refused");
    expect(all("[role=dialog] button", "Make")).toHaveLength(0);
    await more("Revoke…");
    expect(api.revoke).toHaveBeenCalledWith("a");
  });
});

describe("making an address", () => {
  it("takes one click, copies it and shows the command", async () => {
    await openWith();
    await click(button("Make address", "[role=dialog]"));
    expect(api.create).toHaveBeenCalledWith("res_1", { publicPort: 23000, note: undefined });
    expect(writeText).toHaveBeenCalledWith("https://new.example.com");
    expect(popup().textContent).toContain("kild-tcp https://new.example.com");
    expect(popup().querySelector('[title*="a wildcard covers"]')).toBeTruthy();
    expect(all("li button", "1 HTTP address")).toHaveLength(1);
  });

  it("sends the note on Enter", async () => {
    await openWith();
    const note = popup().querySelector<HTMLInputElement>('input[aria-label^="Who"]')!;
    await type(note, " Grace ");
    await act(async () => void note.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true })));
    await settle();
    expect(api.create).toHaveBeenCalledWith("res_1", { publicPort: 23000, note: "Grace" });
  });

  it("shows what the server says when it refuses, and keeps the note", async () => {
    api.create.mockRejectedValue(new ApiError(409, "TCP over HTTP is switched off", "Switch it on in Settings.", "tcp_http_disabled"));
    await openWith();
    const note = popup().querySelector<HTMLInputElement>('input[aria-label^="Who"]')!;
    await type(note, "Grace");
    await click(button("Make address", "[role=dialog]"));
    expect(popup().querySelector("[role=alert]")!.textContent).toContain("TCP over HTTP is switched off");
    expect(note.value).toBe("Grace");
  });

  it("is view only without rights", async () => {
    canDeploy = false;
    await openWith(address("a"));
    expect((button("Make another", "[role=dialog]") as HTMLButtonElement).disabled).toBe(true);
    expect((await menu(popup().querySelector("li > div")!)).find((m) => m.textContent!.startsWith("Revoke…"))!.getAttribute("aria-disabled")).toBe("true");
    await act(async () => closeContextMenu());
    expect(popup().textContent).toContain("You need deploy rights");
    await click(popup().querySelector<HTMLElement>("[role=switch]")!);
    expect(api.update).not.toHaveBeenCalled();
  });
});

describe("an address", () => {
  it("copies its URL and its command", async () => {
    await openWith(address("a"));
    await click(button("Copy command", "[role=dialog]"));
    expect(writeText).toHaveBeenLastCalledWith("kild-tcp https://a.example.com");
    await click(button("Copy address", "[role=dialog]"));
    expect(writeText).toHaveBeenLastCalledWith("https://a.example.com");
  });

  it("switches off at once, and back when the server refuses", async () => {
    let refuse!: (e: Error) => void;
    api.update.mockReturnValue(new Promise((_, no) => (refuse = no)));
    await openWith(address("a"));
    const on = () => popup().querySelector("[role=switch]")!.getAttribute("aria-checked");
    await click(popup().querySelector<HTMLElement>("[role=switch]")!);
    expect(api.update).toHaveBeenCalledWith("a", { disabled: true });
    expect(on()).toBe("false");
    await act(async () => refuse(new ApiError(403, "Not allowed")));
    await settle();
    expect(on()).toBe("true");
    expect(toast).toHaveBeenCalledWith(expect.objectContaining({ tone: "danger", title: "Couldn't switch the address off" }));
  });

  it("is revoked only after a confirmation that counts the open connections", async () => {
    await openWith(address("a", { open: 0 }));
    list[0]!.open = 3; // the list on screen is older than this
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await more("Revoke…");
    expect(confirm).toHaveBeenCalledWith(expect.objectContaining({ danger: true, body: expect.stringContaining("3 open connections close at once") }));
    expect(api.revoke).not.toHaveBeenCalled();
    await more("Revoke…");
    expect(api.revoke).toHaveBeenCalledWith("a");
    expect(all("li button", "Make an HTTP address")).toHaveLength(1);
  });

  it("has every action in its menu, revoke last", async () => {
    await openWith(address("a"));
    const items = (await menu(popup().querySelector("li > div")!)).map((m) => m.textContent);
    expect(items).toEqual(["Copy address", "Copy command", "Switch off", "Edit note", "Revoke…"]);
    expect(popup()).not.toBeNull();
  });

  it("saves its note on Enter; Escape puts the old one back and keeps the popover", async () => {
    await openWith(address("a", { note: "old" }));
    const note = () => popup().querySelector<HTMLInputElement>('input[aria-label="Note"]')!;
    const key = async (k: string) => {
      await act(async () => void note().dispatchEvent(new KeyboardEvent("keydown", { key: k, bubbles: true, cancelable: true })));
      await settle();
    };
    expect(note()).toBeNull();
    await more("Edit note");
    await type(note(), "wrong");
    await key("Escape");
    expect(note()).toBeNull();
    expect(popup()).not.toBeNull();
    expect(api.update).not.toHaveBeenCalled();
    await more("Edit note");
    expect(note().value).toBe("old");
    await type(note(), "new");
    await key("Enter");
    expect(api.update).toHaveBeenCalledExactlyOnceWith("a", { note: "new" });
    expect(popup().textContent).toContain("new");
  });

  it("lists who is connected", async () => {
    await openWith(address("a", { open: 1, clients: [{ who: "ada@example.com", ip: "203.0.113.5", since: "2026-01-01T00:00:00Z", bytesIn: 1, bytesOut: 2 }] }));
    expect(popup().querySelector('[aria-label="Connected now"]')!.textContent).toContain("ada@example.com");
  });
});

describe("what people should know", () => {
  it("warns when nobody has to sign in, and only then", async () => {
    await openWith(address("a", { signIn: false }));
    expect(popup().textContent).toContain("Anyone with the address reaches this port");
    await act(async () => root.render(null));
    queryClient.clear();
    await openWith(address("a"));
    expect(popup().textContent).not.toContain("Anyone with the address");
    expect(popup().textContent).toContain("signing in through the browser");
  });

  it("says why connections are refused and what to do", async () => {
    await openWith(address("a", { serving: false }));
    expect(popup().textContent).toContain("Deploy the change that adds it, or revoke");
  });

  it("says why the list didn't load", async () => {
    api.list.mockRejectedValue(new ApiError(403, "Not allowed", "Ask a project admin."));
    await show([TCP]);
    await click(button("Make an HTTP address"));
    expect(popup().querySelector("[role=alert]")!.textContent).toContain("Not allowed");
  });
});

describe("the public port beside the addresses", () => {
  it("is offered to be closed once there is an address, and closes only after a yes", async () => {
    await openWith();
    expect(popup().textContent).not.toContain("still open");
    await click(button("Make address", "[role=dialog]"));
    expect(popup().textContent).toContain("h:23000 is still open");
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await click(button("Close the port…", "[role=dialog]"));
    expect(confirm).toHaveBeenCalledWith(expect.objectContaining({ danger: true, body: expect.stringContaining("loses access") }));
    expect(changed).not.toHaveBeenCalled();
    await click(button("Close the port…", "[role=dialog]"));
    expect(changed).toHaveBeenCalledExactlyOnceWith([{ ...TCP, closed: true }]);
  });

  it("opens again, from the popover and the row's menu", async () => {
    list = [address("a")];
    await show([{ ...TCP, closed: true }]);
    expect((await menu(el.querySelector("li")!)).map((m) => m.textContent)).toContain("Open the public port again…");
    await act(async () => closeContextMenu());
    await click(button("1 HTTP"));
    expect(popup().textContent).toContain("Only these addresses reach it");
    await click(button("Open it…", "[role=dialog]"));
    expect(changed).toHaveBeenCalledExactlyOnceWith([TCP]);
  });
});

describe("the way to the policy", () => {
  it.each(["service", "database"])("opens the Access section of a %s", async (k) => {
    kind = k;
    const setTab = vi.fn();
    setPanel({ envId: "env_1", resourceId: "res_1", setTab, close: vi.fn() });
    await openWith(address("a", { signIn: false }));
    await click(button("Open to anyone", "[role=dialog]"));
    expect(setTab).toHaveBeenCalledWith("access");
    setPanel(null);
  });
});

describe("staying fresh", () => {
  const emit = async (topic: string, ...evs: object[]) => {
    await act(async () => {
      for (const ev of evs) for (const s of [...live]) if (s.topic === topic) s.on({ topic, payload: {}, ...ev });
    });
    await settle();
  };
  const status = (state: string, resourceId = "res_1") => ({ kind: "resource.status", id: resourceId, payload: { case: "status", value: { resourceId, state } } });

  it.each([
    ["the policy changed", { kind: "access.updated", id: "res_1" }],
    ["a revision was applied", { kind: "revision.created", id: "env_1" }],
    ["a deployment finished", status("active")],
  ])("reads the list again when %s", async (_, ev) => {
    await openWith(address("a", { signIn: false, serving: false }));
    list = [address("a")];
    await emit("env.env_1", ev);
    expect(popup().textContent).toContain("signing in through the browser");
    expect(popup().textContent).not.toContain("connections are refused");
  });

  it("follows a default policy", async () => {
    await openWith(address("a", { signIn: false }));
    list = [address("a")];
    await emit("project.p", { kind: "access.default.updated", id: "p" });
    expect(popup().textContent).toContain("signing in through the browser");
  });

  it("sends one request per burst, and none for other services or unfinished deployments", async () => {
    list = [address("a")];
    await show([TCP]);
    api.list.mockClear();
    await emit("env.env_1", { kind: "access.updated", id: "res_2" }, status("building"), status("active", "res_2"));
    expect(api.list).not.toHaveBeenCalled();
    await emit("env.env_1", { kind: "revision.created", id: "env_1" }, { kind: "access.updated", id: "res_1" }, status("active"), { kind: "tcphttp.updated", id: "a" });
    expect(api.list).toHaveBeenCalledTimes(1);
  });
});

describe("getting kild-tcp", () => {
  it("offers this computer's download first", async () => {
    await openWith();
    const a = popup().querySelector<HTMLAnchorElement>('a[href^="https://dl"]')!;
    expect(a.href).toBe("https://dl.example.com/win");
    expect(button("Other platforms", "[role=dialog]")).toBeTruthy();
  });

  it("explains a development build, which has none", async () => {
    downloads = { items: [] };
    await openWith();
    expect(popup().textContent).toContain("development build of Kild");
    expect(popup().textContent).toContain("tools/kild-tcp");
  });
});
