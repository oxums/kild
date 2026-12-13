// Start-up: pick the backend (server or in-browser mock), install the API,
// create the live client, and load settings without blocking first paint.
//
// Mode: `?mock=1` (sticky for the tab via sessionStorage), `?mock=0` clears it.
// Otherwise GET /v1/health is probed for ui.live.probe_timeout; in development
// an unreachable server falls back to the mock, in production the app stays
// live and the client keeps reconnecting.
import { api, setApi } from "@/api/api";
import { createHttpApi } from "@/api/http";
import { LiveClient, setLiveClient } from "@/live/client";
import { wsSocketFactory } from "@/live/socket";
import { getSetting, loadResolved, mergeDefs } from "@/settings/store";

export type BootMode = "live" | "mock";

const MOCK_KEY = "kild.mock";
let mode: BootMode | null = null;
let booted: Promise<{ mode: BootMode; client: LiveClient }> | null = null;

/** The backend in use, or null before boot. Drives the "Mock data" badge. */
export function bootMode(): BootMode | null {
  return mode;
}

export function boot(): Promise<{ mode: BootMode; client: LiveClient }> {
  return (booted ??= run());
}

async function run(): Promise<{ mode: BootMode; client: LiveClient }> {
  const wantMock = await pickMock();
  let client: LiveClient;
  if (wantMock) {
    const { startMock } = await import("@/mock/index");
    const m = startMock();
    setApi(m.api);
    client = new LiveClient(m.socketFactory);
    mode = "mock";
  } else {
    setApi(createHttpApi());
    client = new LiveClient(wsSocketFactory());
    mode = "live";
  }
  setLiveClient(client);
  void loadSettings();
  return { mode, client };
}

async function pickMock(): Promise<boolean> {
  const param = new URLSearchParams(location.search).get("mock");
  try {
    if (param === "1") sessionStorage.setItem(MOCK_KEY, "1");
    if (param === "0") sessionStorage.removeItem(MOCK_KEY);
    if (sessionStorage.getItem(MOCK_KEY) === "1") return true;
  } catch {
    if (param === "1") return true;
  }
  if (param === "0") return false;
  const healthy = await probe();
  if (!healthy && import.meta.env.DEV) {
    console.warn("[kild] server unreachable, using in-browser mock data. Add ?mock=0 to stop.");
    return true;
  }
  return false;
}

async function probe(): Promise<boolean> {
  try {
    const res = await fetch("/v1/health", { signal: AbortSignal.timeout(getSetting("ui.live.probe_timeout")), credentials: "include" });
    // The Vite proxy answers 502/504 (or the SPA's index.html) when the Go server is down.
    return res.ok && !(res.headers.get("Content-Type") ?? "").includes("text/html");
  } catch {
    return false;
  }
}

/** Settings arrive after first paint; until then the generated defaults apply. */
export async function loadSettings(): Promise<void> {
  try {
    const { defs, values } = await api.settings();
    mergeDefs(defs);
    loadResolved(values);
  } catch {
    // Signed out or offline: defaults apply; the shell reloads after sign-in.
  }
}
