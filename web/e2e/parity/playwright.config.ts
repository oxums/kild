// Railway parity checklist, UI half: a fresh `kild dev --reset` (fake components)
// behind its own Vite dev server, driven in Chromium. Run with `just parity-ui`.
//
// Its own package (not a project in test/e2e): Playwright resolves @playwright/test
// from each spec's folder, so specs here need their own install; and one runner
// process must never load two copies of @playwright/test, so nothing is imported
// from test/e2e. The approach is test/e2e's (global-setup.ts), on its own ports and
// data dir so it runs next to `just e2e` and `just dev`.
//
// Env: KILD_PARITY_UI_PORT (kild, default 20150), KILD_PARITY_UI_WEB_PORT (Vite,
// default 20151), KILD_PARITY_BIN (prebuilt kild), KILD_PARITY_STARTUP (ms, default
// 90000), KILD_PARITY_VERBOSE=1 (echo kild's output).
import { fileURLToPath } from "node:url";
import { defineConfig, devices } from "@playwright/test";

export const KILD_PORT = Number(process.env.KILD_PARITY_UI_PORT ?? 20150);
export const WEB_PORT = Number(process.env.KILD_PARITY_UI_WEB_PORT ?? 20151);
export const WEB_URL = `http://localhost:${WEB_PORT}`;
export const AUTH_FILE = fileURLToPath(new URL("./.auth/owner.json", import.meta.url));

export default defineConfig({
  testDir: "./tests",
  fullyParallel: false,
  workers: 1, // one instance, one owner
  retries: process.env.CI ? 1 : 0,
  timeout: 120_000,
  expect: { timeout: 20_000 },
  reporter: process.env.CI ? [["list"], ["html", { open: "never" }]] : "list",
  globalSetup: "./global-setup.ts",
  use: {
    baseURL: WEB_URL,
    storageState: AUTH_FILE, // the owner, signed in by global-setup.ts
    trace: "retain-on-failure",
    video: "retain-on-failure",
    ...devices["Desktop Chrome"],
    viewport: { width: 1440, height: 900 },
  },
  webServer: {
    // Vite proxies /v1 (HTTP and the live WebSocket) to the kild started in global-setup.ts.
    command: `bunx vite --port ${WEB_PORT} --strictPort --bypass-lock`,
    cwd: "../..",
    url: WEB_URL,
    env: { KILD_PORT: String(KILD_PORT) },
    reuseExistingServer: false,
    timeout: 120_000,
  },
});
