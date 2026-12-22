// The Connection string section: off, staged, on, blocked; copy and reveal; and connecting a service.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import type { CompatView } from "@/gen/api/types.gen";
import { connectTo } from "@/templates/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { setCompatApi, type CompatApi } from "./api";
import { connectCompat } from "./ops";
import { CompatSection } from "./Section";

vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/ui/toast", () => ({ toast: vi.fn() }));
vi.mock("@/templates/ops", () => ({ connectTo: vi.fn(async () => true) }));
vi.mock("./Traffic", () => ({ CompatTraffic: () => null })); // uPlot needs a canvas
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: ({ children, hash }: { children: ReactNode; hash: string }) => <a href={`#${hash}`}>{children}</a> }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const SECRET = "s3cr3t";
const url = (k: string) => `redis://default:${k}@kv-cache.internal:6379/0`;
const view = (o: Partial<CompatView> = {}): CompatView => ({
  id: "res_kv", name: "cache", kind: "kv", environmentId: "env_1", enabled: true, public: false, fifo: false, addresses: [], setting: "kv.compat.enabled", maxKeys: 20,
  variables: [{ name: "REDIS_URL", value: url("••••••••"), secret: true, about: "" }, { name: "REDIS_HOST", value: "kv-cache.internal", secret: false, about: "" }],
  keys: [{ id: "kvk_1", name: "First key", permission: "readwrite", primary: true, createdAt: "2026-01-01T00:00:00Z" }],
  supported: [{ group: "Strings", name: "GET", summary: "Reads a value", write: false }],
  ...o,
});

let el: HTMLDivElement;
let root: Root;
let config: object;
let deployed: CompatView | null;
const writeText = vi.fn<(s: string) => Promise<void>>(async () => {});
const stageUpdate = vi.fn(async (_env: string, _id: string, p: { config?: object }) => ((config = p.config!), { id: "cs", changes: [{ resourceId: "res_kv", op: "update", path: "config.compat.enabled" }] }));
const reveal = vi.fn(async () => ({ key: view().keys[0]!, values: { REDIS_URL: url(SECRET), REDIS_HOST: "kv-cache.internal", REDIS_PORT: "6379", REDIS_PASSWORD: SECRET } }));
const variables = vi.fn(async (): Promise<{ name: string; value?: string }[]> => []);

beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  config = {};
  deployed = view({ enabled: false, keys: [] });
  setCompatApi({
    get: async () => {
      if (!deployed) throw new ApiError(404, "Not found", "");
      return deployed;
    },
    reveal,
  } as unknown as CompatApi);
  const resource = (id: string, name: string, kind: string, c: object) => ({ id, name, kind, hostname: name, config: c, references: [] });
  const environmentView = async () => ({ environment: { id: "env_1", projectId: "p", headRevision: 1 }, resources: [resource("res_kv", "cache", "kv", config), resource("res_q", "jobs", "queue", { compat: { enabled: true } }), resource("res_app", "app", "service", {})], changeset: null });
  setApi({ environmentView, stageUpdate, variables, settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  setCompatApi(null);
  queryClient.clear();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
  vi.useRealTimers();
  Reflect.deleteProperty(navigator, "clipboard");
});

const settle = async () => {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const show = async () => {
  await act(async () =>
    root.render(
      <QueryClientProvider client={queryClient}>
        <CompatSection envId="env_1" id="res_kv" kind="kv" />
      </QueryClientProvider>,
    ),
  );
  await settle();
};
const by = (label: string) => el.querySelector<HTMLElement>(`[aria-label="${label}"]`)!;
const click = async (n: HTMLElement) => {
  await act(async () => n.click());
  await settle();
};

describe("Connection string section", () => {
  it("off: only the switch; turning it on is staged, and the string's place says when it comes", async () => {
    await show();
    expect(by("Reveal the key")).toBeNull();
    await click(by("Connection string").querySelector<HTMLElement>("[role=switch]")!);
    expect(stageUpdate).toHaveBeenCalledWith("env_1", "res_kv", { config: { compat: { enabled: true, public: false, addresses: [] } } });
    expect(el.textContent).toContain("It shows here once you deploy");
    expect(el.textContent).toContain("Staged: it turns on when you deploy.");
    expect((by("Reveal the key") as HTMLButtonElement).disabled).toBe(true);
    expect(vi.mocked(toast).mock.calls[0]![0]).toMatchObject({ title: "Connection string of cache staged" });
  });

  it("works on a store that was never deployed", async () => {
    deployed = null;
    config = { compat: { enabled: true } };
    await show();
    expect(el.textContent).toContain("It shows here once you deploy");
    expect(el.textContent).not.toContain("Couldn't read");
  });

  it("copies the real string without showing it, and the eye shows and hides it", async () => {
    config = { compat: { enabled: true } };
    deployed = view();
    await show();
    await click(by("Copy REDIS_URL"));
    expect(writeText).toHaveBeenLastCalledWith(url(SECRET));
    expect(el.textContent).not.toContain(SECRET);
    await click(by("Reveal the key"));
    expect(el.textContent).toContain(SECRET);
    await click(by("Hide the key"));
    expect(el.textContent).not.toContain(SECRET);
    expect(el.textContent).toContain("First key");
  });

  it("asks before it turns off a string in use, and closes the outside with it", async () => {
    config = { valueMaxBytes: 5, compat: { enabled: true, public: true, addresses: ["203.0.113.7"] } };
    deployed = view({ public: true, addresses: ["203.0.113.7"] });
    await show();
    const sw = by("Connection string").querySelector<HTMLElement>("[role=switch]")!;
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await click(sw);
    expect(stageUpdate).not.toHaveBeenCalled();
    await click(sw);
    expect(stageUpdate).toHaveBeenCalledWith("env_1", "res_kv", { config: { valueMaxBytes: 5, compat: { enabled: false, public: false, addresses: ["203.0.113.7"] } } });
    expect(el.textContent).toContain("Staged: it turns off when you deploy.");
  });

  it("blocked by an admin: the switch is off limits, with why and a link to the setting", async () => {
    deployed = view({ enabled: false, keys: [], blocked: "an admin turned connection strings off with setting kv.compat.enabled. Turn it on: kild config set kv.compat.enabled true" });
    await show();
    const sw = by("Connection string").querySelector<HTMLElement>("[role=switch]")!;
    expect(sw.getAttribute("aria-disabled") ?? sw.hasAttribute("data-disabled")).toBeTruthy();
    expect(el.textContent).toContain("An admin turned connection strings off");
    expect(el.querySelector("a")?.getAttribute("href")).toBe("#kv.compat.enabled");
  });
});

describe("connecting a service", () => {
  beforeEach(async () => {
    await show(); // loads the environment into the cache
    expect(queryClient.getQueryData(qk.env("env_1"))).toBeTruthy();
  });
  it("asks first and uses the SQS_ names when the service has AWS keys", async () => {
    variables.mockResolvedValue([{ name: "AWS_ACCESS_KEY_ID", value: "${{ media.AWS_ACCESS_KEY_ID }}" }]);
    await connectCompat("env_1", "res_q", "res_app");
    expect(vi.mocked(confirm).mock.calls[0]![0].title).toBe("app already has AWS keys");
    const staged = vi.mocked(connectTo).mock.calls[0]![3]!;
    expect(staged).toMatchObject({ SQS_ACCESS_KEY_ID: "SQS_ACCESS_KEY_ID", SQS_SECRET_ACCESS_KEY: "SQS_SECRET_ACCESS_KEY" });
    expect(staged).not.toHaveProperty("AWS_ACCESS_KEY_ID");
  });
  it("stages nothing twice", async () => {
    variables.mockResolvedValue([{ name: "REDIS_URL", value: "${{ cache.REDIS_URL }}" }]);
    expect(await connectCompat("env_1", "res_kv", "res_app")).toBe(false);
    expect(connectTo).not.toHaveBeenCalled();
    expect(vi.mocked(toast).mock.calls[0]![0].title).toMatch(/already reads/);
  });
});
