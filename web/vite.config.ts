import babel from "@rolldown/plugin-babel";
import tailwindcss from "@tailwindcss/vite";
import react, { reactCompilerPreset } from "@vitejs/plugin-react";
import { fileURLToPath, URL } from "node:url";
import { defineConfig } from "vitest/config";

// The Go server's address for the dev proxy. KILD_PORT matches the server's own env var.
const port = process.env.KILD_PORT ?? "7680";
const target = process.env.KILD_API ?? `http://127.0.0.1:${port}`;
// For the local server the Host header is kept (changeOrigin off), so the browser's
// Origin matches it: the server's CSRF check and the live socket's origin check
// pass on whatever port Vite picked (it moves to 5174 when 5173 is busy), and the
// host-only session cookie belongs to the Vite origin. A remote KILD_API needs
// its own Host (virtual hosting) and then relies on server.http.trusted_origins.
const changeOrigin = !!process.env.KILD_API;

export default defineConfig({
  plugins: [react(), babel({ presets: [reactCompilerPreset()] }), tailwindcss()],
  resolve: {
    alias: [
      { find: "@", replacement: fileURLToPath(new URL("./src", import.meta.url)) },
      // Only the grammars the diff view uses (src/screens/shiki-langs.ts).
      { find: /^shiki\/langs$/, replacement: fileURLToPath(new URL("./src/screens/shiki-langs.ts", import.meta.url)) },
    ],
  },
  server: {
    port: 5173,
    fs: { allow: [".."] }, // the SDK of workflows (src/workflows/Empty.tsx)
    proxy: { "/v1": { target, ws: true, changeOrigin } },
  },
  // Source maps are 2/3 of dist and dist is embedded in the binary: off unless KILD_SOURCEMAPS=1.
  build: {
    target: "es2023",
    sourcemap: process.env.KILD_SOURCEMAPS === "1",
    // LGPL: a file of its own, which anyone can replace (src/vendor/spice-html5/LICENSE.txt).
    rolldownOptions: { output: { codeSplitting: { groups: [{ name: "spice-html5", test: /src[\\/]vendor[\\/]spice-html5/ }] } } },
  },
  test: {
    environment: "jsdom",
    include: ["src/**/*.test.{ts,tsx}", "bombadil/*.test.ts"],
    // Each worker is a jsdom process (~150 MB); many agents run tests at once on one machine.
    maxWorkers: Number(process.env.KILD_TEST_WORKERS) || 2,
  },
});
