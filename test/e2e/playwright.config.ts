// Kild end-to-end suite: a real `kild dev --reset` (fake components) behind the
// Vite dev server, driven in Chromium. Run with `just e2e` from the repo root.
//
// Ports and the data directory are env-tunable so the suite never collides with
// a `just dev` already running on the default ports.
import { defineConfig, devices } from "@playwright/test";

export const KILD_PORT = Number(process.env.KILD_E2E_PORT ?? 7781);
export const WEB_PORT = Number(process.env.KILD_E2E_WEB_PORT ?? 5281);
export const WEB_URL = `http://localhost:${WEB_PORT}`;

export default defineConfig({
  outputDir: `test-results-${KILD_PORT}`, // per port, like the data dir: parallel runs must not share it
  testDir: "./tests",
  fullyParallel: false,
  workers: 1, // one instance, one owner, one shared database
  retries: process.env.CI ? 1 : 0,
  timeout: 180_000,
  expect: { timeout: 20_000 },
  reporter: process.env.CI ? [["list"], ["html", { open: "never" }]] : "list",
  globalSetup: "./global-setup.ts",
  use: {
    baseURL: WEB_URL,
    trace: "retain-on-failure",
    video: "retain-on-failure",
    ...devices["Desktop Chrome"],
    viewport: { width: 1440, height: 900 },
  },
  webServer: {
    // Vite proxies /v1 (HTTP and the live WebSocket) to the kild started in global-setup.ts.
    command: `bunx vite --port ${WEB_PORT} --strictPort --bypass-lock`, // its own port: may run next to `just dev`
    cwd: "../../web",
    url: WEB_URL,
    env: { KILD_PORT: String(KILD_PORT) },
    reuseExistingServer: false,
    timeout: 120_000,
  },
});
