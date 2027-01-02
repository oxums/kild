// The in-browser backend: `?mock=1` or an unreachable server in dev.
// Dev hooks on window.__kildMock: drop(), resync(), goodbye(reason), crash(id?),
// fail(rate), refresh(), reset(), server, pitr(scene), upgrade(refusal), fixes(scene).
import type { KildApi } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import type { LiveSocket } from "@/live/socket";
import { getSetting } from "@/settings/store";
import { seedAiComponents } from "@/settings/ai/mock";
import type { FixScene } from "@/fixes/mock";
import { createMockApi } from "./api";
import { seedRandom } from "./random";
import { MockServer, STORAGE_KEY } from "./server";
import { MockSocket } from "./socket";

export interface MockHooks {
  server: MockServer;
  /** Drop every live connection (the client reconnects). */
  drop(): void;
  /** Forget the event log and drop: the client's resume turns into a Resync. */
  resync(): void;
  /** Send Goodbye; "auth_expired" signs the socket out. */
  goodbye(reason?: string, retryAfterMs?: number): void;
  /** Crash a component (a random serving one without id). */
  crash(id?: string): void;
  /** Lets this share of the requests fail, 0 to 1, instead of ui.mock.api_failure_rate; nothing to go back to the setting. */
  fail(rate?: number): void;
  /** Everything on the page is asked for again. */
  refresh(): void;
  /** Back to the seed data (reloads the page). */
  reset(): void;
  /** Shows a state of point-in-time recovery (src/backups/pitr/mock.ts SCENES), once a database's backups were opened. */
  pitr?(scene: string, envId?: string, resourceId?: string): void;
  /** Shows a state of time travel (src/envs/travel/mock.ts SCENES), once a canvas was opened. */
  travel?(scene: string, envId?: string): void;
  /** Refuses upgrades: "ha" for a database with several servers, "forbidden" for a person without the rights, nothing to stop. After the upgrade sheet was opened. */
  upgrade?(refusal?: "ha" | "forbidden", resourceId?: string): void;
  /** What can go wrong under "How to fix": no_agent, unreachable, slow, went_away, missing, none, no_provider, no_answer; nothing to stop (src/fixes/mock.ts). After a card was opened. */
  fixes?(scene?: FixScene): void;
}

declare global {
  interface Window {
    __kildMock?: MockHooks;
  }
}

let running: { api: KildApi; socketFactory: () => LiveSocket; server: MockServer } | null = null;

export function startMock(): { api: KildApi; socketFactory: () => LiveSocket } {
  if (running) return running;
  seedRandom();
  let failing: number | undefined;
  const server = new MockServer();
  const api = createMockApi(server, {
    latency: () => [getSetting("ui.mock.latency_min"), getSetting("ui.mock.latency_max")],
    failureRate: () => failing ?? getSetting("ui.mock.api_failure_rate"),
  });
  seedAiComponents(server);
  server.start();
  running = { api, socketFactory: () => new MockSocket(server), server };
  if (typeof window !== "undefined") {
    // oxlint-disable-next-line no-underscore-dangle -- the documented dev hook name
    window.__kildMock = {
      server,
      drop: () => server.dropAll(),
      resync: () => server.resync(),
      goodbye: (reason = "shutdown", retryAfterMs = 1000) => server.goodbye(reason, retryAfterMs),
      crash: (id) => server.crash(id),
      fail: (rate) => void (failing = rate),
      refresh: () => void queryClient.invalidateQueries(),
      reset: () => {
        server.dispose();
        sessionStorage.removeItem(STORAGE_KEY);
        location.reload();
      },
    };
    window.addEventListener("pagehide", () => server.persistNow());
  }
  return running;
}

/** For tests: stop timers and forget the instance. */
export function stopMock(): void {
  running?.server.dispose();
  running = null;
}

/** The running MockServer, for feature mocks that publish their own events (src/mock/backups.ts). */
export const mockServer = () => running?.server ?? null;
