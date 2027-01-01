// run.ts as a whole, in a repository of its own, with stand-ins for bun's installs, the build and Bombadil: what it
// makes of traces, when it may say "No violation", and what it leaves behind. No browser, no network, no Docker.
// On Windows the browser is in a container, for which there is no stand-in, so this runs on Linux and macOS.
import { spawn, spawnSync } from "node:child_process";
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, utimesSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

const HERE = import.meta.dirname;
const BUN = spawnSync("sh", ["-c", "command -v bun"], { encoding: "utf8" }).stdout?.trim();

let dir = "";
const at = (...p: string[]) => join(dir, ...p);
const put = (file: string, text: string, mode = 0o644) => {
  mkdirSync(dirname(at(file)), { recursive: true });
  writeFileSync(at(file), text);
  chmodSync(at(file), mode);
};
const env = () => ({ ...process.env, CI: "1", PATH: `${at("bin")}:${process.env.PATH}`, FAKE: at("fake"), TMPDIR: at("tmp"), CHROME: at("fake/bombadil"), KILD_BOMBADIL_STATE: at("state"), KILD_BOMBADIL_MIN_FREE: "0", KILD_BOMBADIL_PORT: "21860" });
const args = (words: string[]) => [at("repo/web/bombadil/run.ts"), ...words];
function bombadil(...words: string[]) {
  const r = spawnSync(BUN, args(words), { cwd: at("repo"), env: env(), encoding: "utf8", timeout: 20_000 });
  return { code: r.status, out: r.stdout + r.stderr };
}
const start = (...words: string[]) => {
  const p = spawn(BUN, args(words), { cwd: at("repo"), env: env(), stdio: "ignore" });
  return { p, ended: new Promise<number | null>((r) => p.on("exit", r)) };
};
const until = async (f: () => boolean) => {
  for (let i = 0; i < 200 && !f(); i++) await new Promise((r) => setTimeout(r, 50));
  expect(f()).toBe(true);
};

/** One state of a trace: after `action`, with what our properties said. `ready` is the app on the screen (actions.ts). */
const state = (action: unknown, said: Record<string, unknown> = {}, ready = true) =>
  JSON.stringify({
    metadata: {
      action,
      state: { url: "http://localhost:21860/settings", branches: [] },
      violations: Object.keys(said).map((name) => ({ name })),
      snapshots: [{ name: "ready", value: ready }, ...Object.entries(said).map(([n, value]) => ({ name: n === "noUncaughtExceptions" ? "uncaughtExceptions" : `=${n}`, value: n === "noUncaughtExceptions" ? [value] : value }))],
    },
  });
const look = { Custom: { name: "look", arguments: [60] } };
const click = (what: string) => ({ Click: { fingerprint: { tag: "button", role: "button", accessible_name: what } } });
const quiet = [state(null), state(look)];
/** What the browser sees in its n-th round, in `again`, or while it makes the steps fewer. */
const sees = (when: string, lines: string[]) => put(`fake/${when}`, `${lines.join("\n")}\n`);

beforeEach(() => {
  dir = mkdtempSync(join(tmpdir(), "kild-bombadil-"));
  for (const f of ["run.ts", "Dockerfile"]) {
    mkdirSync(at("repo/web/bombadil"), { recursive: true });
    copyFileSync(join(HERE, f), at("repo/web/bombadil", f));
  }
  put("repo/web/bombadil/known.json", JSON.stringify({ "nothingJumps on /settings ": "its last height is not remembered" }));
  put("repo/web/package.json", "{}");
  put("repo/sdk/README.md", "sdk"); // the app takes files from there
  mkdirSync(at("tmp"));
  put("bin/bun", `#!/bin/sh
case "$*" in
  install*) b=node_modules/@antithesishq/bombadil/binaries; mkdir -p $b; for n in linux-x64 linux-arm64 darwin-arm64; do cp "$FAKE/bombadil" $b/bombadil-$n; done ;;
  *vite.js*) mkdir -p dist; echo "<div id=root></div>" >dist/index.html ;;
esac
`, 0o755);
  put("fake/bombadil", `#!/bin/sh
[ "$1" = trace ] && exec cat "$3"
kind=$2
while [ $# -gt 0 ]; do [ "$1" = --output-path ] && out=$2; shift; done
if [ "$kind" = fuzz ]; then
  n=$(($(cat "$FAKE/rounds" 2>/dev/null || echo 0) + 1)); echo $n >"$FAKE/rounds"
  kind=round-$n; out=$(dirname "$out")/run-0.bin
fi
[ -e "$FAKE/slow-$kind" ] && { touch "$FAKE/began-$kind"; sleep 4; }
[ -e "$FAKE/$kind" ] || exit 1
cp "$FAKE/$kind" "$out"
`, 0o755);
  const git = spawnSync("sh", ["-c", "git init -q && git add -A && git -c user.name=t -c user.email=t@t commit -qm t"], { cwd: at("repo"), encoding: "utf8" });
  expect(git.stderr).toBe("");
});
afterEach(() => rmSync(dir, { recursive: true, force: true }));

describe.skipIf(process.platform === "win32" || !BUN)("run.ts", () => {
  it("takes the same fault for one, whatever its numbers and ids, and tells the steps to it", () => {
    sees("round-1", [state(null), state(look), state(click("Save")), state({ PressKey: { code: 27 } }, { loadingEnds: "on /p/prj_a1 button “Save” loads for 12 s (3 of 4)" })]);
    sees("round-2", [state(null), state(click("Other"), { loadingEnds: "on /p/prj_b2 button “Save” loads for 15 s" }), state(look, { ourMenuOnly: "the browser's menu opens on main" })]);
    const { code, out } = bombadil("once", "--time", "40s", "--round", "20s", "--shrink", "0s");
    expect(code).toBe(2);
    expect(out).toContain("2 different violations");
    expect(out).toMatch(/loadingEnds: .*\n.*seen 2×.*\n {2}1\. click button “Save”\n {2}2\. press Esc\n/);
  });

  it("fails a run for a new fault and not for a known one, and shows both", () => {
    const jumps = (page: string) => [state(null), state(click("Save"), { nothingJumps: `on ${page} section “Updates” jumps by 0, 120` })];
    sees("round-1", jumps("/settings"));
    const known = bombadil("once", "--time", "20s");
    expect(known.code).toBe(0);
    expect(known.out).toContain("its last height is not remembered");
    sees("round-2", jumps("/components"));
    expect(bombadil("once", "--time", "20s", "--shrink", "0s").code).toBe(2);
  });

  it("never says that all is well when it did not see the app", () => {
    sees("round-1", [state(null, {}, false), state({ Custom: { name: "arrive", arguments: [] } }, {}, false)]);
    expect(bombadil("once", "--time", "20s").code, "the page stayed empty").not.toBe(0);
    expect(bombadil("once", "--time", "10s").code, "too short for one round").not.toBe(0);
  });

  it("knows an exception again in the next build, where files and functions have other names", () => {
    const thrown = (at: string) => [state(null), state(click("Save"), { noUncaughtExceptions: `Uncaught Error: no such row\n    at ${at}` })];
    sees("round-1", thrown("JWe (http://localhost:21860/assets/router-D05-uGvz.js:191:93301)"));
    const { out } = bombadil("once", "--time", "20s", "--shrink", "0s");
    const name = /## (\S+)/.exec(out)![1]!;
    sees("test", thrown("http://localhost:21860/assets/router-DfskQC9j.js:187:5120"));
    expect(bombadil("again", name).out).toContain("Still there");
  });

  it("does not call a fault fixed when the browser could not look", () => {
    sees("round-1", [state(null), state(click("Save"), { ourMenuOnly: "the browser's menu opens on main" })]);
    const name = /## (\S+)/.exec(bombadil("once", "--time", "20s", "--shrink", "0s").out)![1]!;
    sees("test", quiet);
    expect(bombadil("again", name)).toMatchObject({ code: 0, out: expect.stringContaining("Not repeated") });
    rmSync(at("fake/test"));
    const failed = bombadil("again", name);
    expect(failed.out).not.toContain("Not repeated");
    expect(failed.code).toBe(1);
  });

  it("keeps what one run found when another one starts", async () => {
    sees("round-1", [state(null), state(click("Save"), { ourMenuOnly: "the browser's menu opens on main", loadingEnds: "on /team main loads for 12 s" })]);
    sees("round-2", quiet);
    sees("slow-shrink", []);
    const first = start("once", "--time", "20s", "--out", at("out"));
    await until(() => existsSync(at("fake/began-shrink")));
    const second = start("once", "--time", "20s");
    expect(await first.ended).toBe(2);
    expect(readFileSync(at("out/FOUND.txt"), "utf8")).toContain("ourMenuOnly");
    await second.ended;
  }, 30_000);

  it("keeps the app the watch serves while other code is tested three times", async () => {
    sees("round-1", quiet);
    sees("slow-round-2", []);
    const git = (line: string) => spawnSync("sh", ["-c", line], { cwd: at("repo") });
    for (const n of [1, 2, 3]) git(`git checkout -q -b other-${n} && echo ${n} >web/x && git add -A && git -c user.name=t -c user.email=t@t commit -qm ${n}`);
    expect(bombadil("watch", "--ref", "other-1~1", "--rest", "0s").out).toContain("The watch runs");
    try {
      await until(() => existsSync(at("fake/began-round-2")));
      for (const n of [1, 2, 3]) bombadil("once", "--ref", `other-${n}`, "--time", "20s", "--port", "21880");
      expect((await fetch("http://127.0.0.1:21860/settings", { signal: AbortSignal.timeout(3000) })).status).toBe(200);
    } finally {
      bombadil("stop");
    }
  }, 60_000);

  it("waits for no run that was killed, also when its number is another program's by now", () => {
    sees("round-1", quiet);
    const left = at("state/work", `once-${process.pid}`);
    mkdirSync(left, { recursive: true });
    utimesSync(left, new Date(0), new Date(0)); // nobody was there since
    expect(bombadil("once", "--time", "20s").code).toBe(0);
  }, 30_000);

  it("leaves no folder and no process when it is stopped in a round", async () => {
    sees("slow-round-1", []);
    const { p, ended } = start("once", "--time", "20s");
    await until(() => existsSync(at("fake/began-round-1")));
    p.kill("SIGTERM");
    await ended;
    expect(readdirSync(at("state/work"))).toEqual([]);
    expect(readdirSync(at("tmp"))).toEqual([]);
    expect(spawnSync("pgrep", ["-f", at("state")], { encoding: "utf8" }).stdout).toBe("");
  }, 30_000);
});
