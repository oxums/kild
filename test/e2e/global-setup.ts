// Builds kild, starts `kild dev --reset` on the suite's own port and data
// directory, and hands the printed one-time setup link to the tests through
// process.env (workers inherit it). The returned function stops the server.
import { spawn, spawnSync } from "node:child_process";
import { mkdirSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { KILD_PORT, WEB_URL } from "./playwright.config";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const exe = process.platform === "win32" ? ".exe" : "";
const STARTUP_TIMEOUT = Number(process.env.KILD_E2E_STARTUP_TIMEOUT ?? 60_000);

export default async function globalSetup() {
  // A built binary, not `go run`: on Windows stopping `go run` leaves the server alive on the port.
  const bin = join(root, "bin", `kild-e2e-${KILD_PORT}${exe}`);
  mkdirSync(dirname(bin), { recursive: true });
  const build = spawnSync("go", ["build", "-o", bin, "./cmd/kild"], { cwd: root, stdio: "inherit", env: { ...process.env, CGO_ENABLED: "0" } });
  if (build.status !== 0) throw new Error("go build ./cmd/kild failed");

  const data = process.env.KILD_E2E_DATA ?? join(root, `.kild-dev-e2e-${KILD_PORT}`); // per port: parallel runs must not share a database; the name must contain "dev" for --reset
  const kild = spawn(bin, ["dev", "--reset", "--data", data, "--listen", `127.0.0.1:${KILD_PORT}`, "--web-url", WEB_URL, "--log-level", "warn"], {
    cwd: root,
    stdio: ["ignore", "pipe", "pipe"],
  });

  let out = "";
  const setupURL = await new Promise<string>((ok, fail) => {
    const timer = setTimeout(() => fail(new Error(`kild did not print a setup link within ${STARTUP_TIMEOUT} ms:\n${out}`)), STARTUP_TIMEOUT);
    const read = (b: Buffer) => {
      out += b.toString();
      const m = out.match(/(https?:\/\/\S+\/setup\?token=\S+)/);
      if (m) {
        clearTimeout(timer);
        ok(m[1]);
      }
    };
    kild.stdout.on("data", read);
    kild.stderr.on("data", read);
    kild.on("exit", (code) => {
      clearTimeout(timer);
      fail(new Error(`kild exited with ${code} before it was ready:\n${out}`));
    });
  });
  // Keep draining output so a full pipe never blocks the server; show it when debugging.
  const echo = (b: Buffer) => process.env.KILD_E2E_VERBOSE && process.stderr.write(b);
  kild.stdout.on("data", echo);
  kild.stderr.on("data", echo);

  process.env.KILD_SETUP_URL = setupURL;
  process.env.KILD_E2E_API = `http://127.0.0.1:${KILD_PORT}`;

  return async () => {
    kild.kill();
    await new Promise((r) => (kild.exitCode !== null ? r(null) : kild.once("exit", r)));
  };
}
