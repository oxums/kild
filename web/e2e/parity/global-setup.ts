// Builds kild (or takes KILD_PARITY_BIN), starts `kild dev --reset` on the parity
// UI port with a temp data dir, redeems the printed setup link through the API and
// saves the owner's session cookie as Playwright storage state. The returned
// function stops the server (by its own handle) and removes the temp dir.
import { spawn, spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { AUTH_FILE, KILD_PORT, WEB_URL } from "./playwright.config";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../../..");
const STARTUP_TIMEOUT = Number(process.env.KILD_PARITY_STARTUP ?? 90_000);
export const OWNER = { name: "Parity Owner", email: "owner@parity.test", password: "correct horse battery staple" };

export default async function globalSetup() {
  const tmp = mkdtempSync(join(tmpdir(), "kild-parity-ui-"));
  let bin = process.env.KILD_PARITY_BIN;
  if (!bin) {
    // A built binary, not `go run`: on Windows stopping `go run` leaves the server alive on the port.
    bin = join(tmp, `kild-parity${process.platform === "win32" ? ".exe" : ""}`);
    const build = spawnSync("go", ["build", "-o", bin, "./cmd/kild"], { cwd: root, stdio: "inherit", env: { ...process.env, CGO_ENABLED: "0" } });
    if (build.status !== 0) {
      rmSync(tmp, { recursive: true, force: true });
      throw new Error("go build ./cmd/kild failed: fix the build, or point KILD_PARITY_BIN at a built kild");
    }
  }

  const data = join(tmp, "data-dev"); // --reset wants "dev" in the name
  const api = `http://127.0.0.1:${KILD_PORT}`;
  const kild = spawn(bin, ["dev", "--reset", "--data", data, "--listen", `127.0.0.1:${KILD_PORT}`, "--web-url", WEB_URL, "--log-level", "warn"], {
    cwd: root,
    stdio: ["ignore", "pipe", "pipe"],
  });
  const stop = async () => {
    if (kild.exitCode === null) {
      kild.kill();
      await new Promise((r) => (kild.exitCode !== null ? r(null) : kild.once("exit", r)));
    }
    for (let i = 0; i < 20; i++) {
      try {
        rmSync(tmp, { recursive: true, force: true });
        return;
      } catch {
        await new Promise((r) => setTimeout(r, 250)); // Windows holds files a moment after exit
      }
    }
    console.warn(`parity: could not remove ${tmp}; delete it by hand`);
  };

  let out = "";
  try {
    const token = await new Promise<string>((ok, fail) => {
      const timer = setTimeout(
        () => fail(new Error(`kild printed no setup link within ${STARTUP_TIMEOUT} ms (KILD_PARITY_STARTUP). Is port ${KILD_PORT} free? Set KILD_PARITY_UI_PORT to move it.\n${out}`)),
        STARTUP_TIMEOUT,
      );
      const read = (b: Buffer) => {
        out += b.toString();
        const m = out.match(/https?:\/\/\S+\/setup\?token=(\S+)/);
        if (m) {
          clearTimeout(timer);
          ok(m[1]);
        }
      };
      kild.stdout.on("data", read);
      kild.stderr.on("data", read);
      kild.once("exit", (code) => {
        clearTimeout(timer);
        fail(new Error(`kild exited with ${code} before it was ready:\n${out}`));
      });
    });
    // Keep draining output so a full pipe never blocks the server.
    const echo = (b: Buffer) => process.env.KILD_PARITY_VERBOSE && process.stderr.write(b);
    kild.stdout.on("data", echo);
    kild.stderr.on("data", echo);

    const res = await fetch(`${api}/v1/setup`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ token, ...OWNER }),
    });
    if (!res.ok) throw new Error(`first-run setup answered ${res.status}: ${await res.text()}`);
    const cookie = res.headers.getSetCookie().find((c) => c.startsWith("kild_session="));
    if (!cookie) throw new Error(`first-run setup set no kild_session cookie: ${res.headers.getSetCookie().join("; ")}`);
    const value = cookie.split(";")[0].slice("kild_session=".length);
    const saved = await fetch(`${api}/v1/setup/recovery-key/saved`, { method: "POST", headers: { Cookie: `kild_session=${value}` } });
    if (!saved.ok) throw new Error(`confirming the recovery key answered ${saved.status}: ${await saved.text()}`);

    // The browser talks to Vite on localhost, which proxies to kild: a host-only cookie for localhost.
    mkdirSync(dirname(AUTH_FILE), { recursive: true });
    const expires = Math.floor(Date.now() / 1000) + 24 * 3600;
    writeFileSync(
      AUTH_FILE,
      JSON.stringify({ cookies: [{ name: "kild_session", value, domain: "localhost", path: "/", expires, httpOnly: true, secure: false, sameSite: "Lax" }], origins: [] }),
    );
    process.env.KILD_PARITY_API = api;
  } catch (e) {
    await stop();
    throw e;
  }
  return stop;
}
