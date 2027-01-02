// Runs Bombadil on the web app with demo data, once or all the time. `bun web/bombadil/run.ts` lists everything.
//
// Everything is kept in .cache/bombadil of the main checkout, also for a worktree, so that a machine has one watch:
//   FOUND.txt      what is wrong now: property, steps, how to repeat it
//   found/<name>/  the trace of each
//   once/          the same of the last single run
//   apps/<tree>/   the built app
import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import { createHash } from "node:crypto";
import { closeSync, cpSync, existsSync, mkdirSync, openSync, readdirSync, readFileSync, renameSync, rmSync, statfsSync, statSync, utimesSync, writeFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import { createServer } from "node:http";
import { arch, platform } from "node:os";
import { dirname, extname, join, resolve } from "node:path";

const HERE = import.meta.dirname;
const ROOT = resolve(HERE, "../..");
const WINDOWS = platform() === "win32";

// ---------------------------------------------------------------- settings

/** Every limit: --name value, or KILD_BOMBADIL_NAME. */
const SETTINGS = {
  time: ["2m", "how long `once` looks for something"],
  "stop-at-first": ["no", "`once` ends after the first round with a violation: yes or no"],
  out: ["", "`once` also copies what it found here"],
  "show-only": ["", "properties, with commas, whose violations are shown and fail no run"],
  coverage: ["no", "`once` also says how much of the code ran, slower: yes or no"],
  ref: ["", "the branch or commit to test; empty is master for the watch"],
  dir: ["", "the checkout to test, with what is not committed in it; empty is this one for `once` and `again`"],
  start: ["", "begin only on this page, for example /settings; empty takes one after the other"],
  seed: ["", "the first seed of the demo data; empty is 1 for `once`, and for the watch the next one it had not"],
  browsers: ["2", "browsers at the same time, 1 or 2"],
  run: ["40s", "how long one browser goes on before a new one begins"],
  round: ["80s", "how long the browsers begin on the same page"],
  shrink: ["60s", "how long the steps to one violation are made fewer; 0s leaves them"],
  "order-wait": ["20s", "how long the app holds a place for what loads above (ui.feedback.order_wait): on a slow computer its own 2.5 s are over while things still load, and what jumps then says nothing"],
  repeat: ["90s", "how long repeating one violation may take"],
  rest: ["5s", "pause of the watch between two rounds"],
  keep: ["40", "violations the watch keeps; those not seen for longest go first"],
  recheck: ["3", "violations that are repeated before each round after the code changed"],
  forget: ["24h", "how long it keeps one that the newest build does not repeat"],
  port: ["21790", "port for the built app; the next free one of ten is taken"],
  cpus: ["2", "CPUs for the browsers' container (Windows)"],
  memory: ["3g", "memory for it (Windows)"],
  "min-free": ["5", "GB that have to stay free on the disk"],
} as const;
type Name = keyof typeof SETTINGS;

const argv = process.argv.slice(2);
const command = argv[0]?.startsWith("--") ? "help" : (argv.shift() ?? "help");
const given: Record<string, string> = {};
const words: string[] = [];
let everything = false;
let unknown = "";
for (let i = 0; i < argv.length; i++) {
  const flag = /^--([a-z-]+)(?:=(.*))?$/.exec(argv[i]!);
  if (!flag) words.push(argv[i]!);
  else if (flag[1] === "all") everything = true;
  else if (!(flag[1]! in SETTINGS)) unknown = flag[1]!;
  else given[flag[1]!] = flag[2] ?? (argv[i + 1]?.startsWith("--") === false ? argv[++i]! : "yes");
}
const set = (n: Name) => given[n] ?? process.env[`KILD_BOMBADIL_${n.toUpperCase().replaceAll("-", "_")}`] ?? SETTINGS[n][0];
const yes = (n: Name) => set(n) === "yes";
const seconds = (n: Name) => {
  const m = /^(\d+)([smh])$/.exec(set(n));
  if (!m) fail(`--${n} ${set(n)} is not a time`, "It needs a number and a unit", `write it like --${n} 90s, 5m or 1h`);
  return Number(m[1]) * { s: 1, m: 60, h: 3600 }[m[2] as "s" | "m" | "h"];
};
const number = (n: Name, least: number, most: number) => {
  const v = Number(set(n));
  if (!(v >= least && v <= most)) fail(`--${n} ${set(n)} does not work`, `It goes from ${least} to ${most}`, `leave it out for ${SETTINGS[n][0]}`);
  return v;
};

/** What a person can put right. Anything else is thrown as it is. */
class Stop extends Error {}
function fail(what: string, why: string, fix: string): never {
  throw new Stop(`bombadil: ${what}.\n  Why: ${why}.\n  Fix: ${fix}.`);
}
const say = (text: string) => console.log(`${new Date().toTimeString().slice(0, 8)} ${text}`);
const now = () => new Date().toISOString();
/** What a power cut left half written counts as not there. */
const json = (file: string): any => {
  try {
    return JSON.parse(readFileSync(file, "utf8"));
  } catch {
    return undefined;
  }
};
const tail = (file: string, n = 600) => (existsSync(file) ? readFileSync(file, "utf8").trim().slice(-n) : "");
/** What a build says went wrong: it stands at the first error, and a long stack of the bundler's own after it. */
const firstError = (file: string) => {
  const text = (existsSync(file) ? readFileSync(file, "utf8") : "").replace(/\x1b\[[\d;]*m/g, "");
  const at = text.search(/^.*error/im);
  return at < 0 ? text.trim().slice(-600) : text.slice(at, at + 900).replace(/\n\s+at .*/g, "").trim();
};

// ---------------------------------------------------------------- where things are

function sh(cmd: string[], o: { cwd?: string; env?: Record<string, string>; ok?: boolean } = {}) {
  const r = spawnSync(cmd[0]!, cmd.slice(1), { cwd: o.cwd ?? ROOT, env: { ...process.env, ...o.env }, encoding: "utf8", maxBuffer: 2 ** 28, windowsHide: true });
  const err = (r.stderr ?? r.error?.message ?? "").trim();
  if (r.status !== 0 && !o.ok) throw new Error(`${cmd.slice(0, 5).join(" ")}: ${err.slice(-800) || r.status}`);
  return { ok: r.status === 0, out: (r.stdout ?? "").trim(), err };
}
const GIT = resolve(ROOT, sh(["git", "rev-parse", "--git-common-dir"]).out);
const STATE = resolve(process.env.KILD_BOMBADIL_STATE ?? join(dirname(GIT), ".cache", "bombadil"));
/** Who this process is: `once` and the watch may be there at the same time. Names its containers and its working folder. */
const role = command === "watching" ? "watch" : `${command}-${process.pid}`;
const own = join(STATE, "work", role);
/** Where its findings are. */
const home = command === "watching" ? STATE : join(STATE, "once");
const IMAGE = "kild-docker-bombadil";
const inBox = (p: string) => (WINDOWS ? `/state${p.slice(STATE.length).replaceAll("\\", "/")}` : p);
const posix = (p: string) => p.replaceAll("\\", "/");

function space() {
  const disk = statfsSync(STATE);
  const free = (disk.bavail * disk.bsize) / 2 ** 30;
  if (free < number("min-free", 0, 100000)) fail(`Only ${free.toFixed(1)} GB are free on the disk of ${STATE}`, `${set("min-free")} GB have to stay free (--min-free)`, "free some space; `bun web/bombadil/run.ts stop --all` removes everything of Bombadil");
}

// ---------------------------------------------------------------- processes of ours

const children = new Set<ChildProcess>();
/** A single run wanted the browsers, so the watch let go of them. */
let gaveWay = false;
/** Ends with its exit code; `limit` seconds later it is killed and the code is null. */
function run(cmd: string[], log: string, o: { cwd?: string; env?: Record<string, string>; limit?: number } = {}): Promise<number | null> {
  const file = openSync(log, "w");
  // A group of its own, so that whatever it started ends with it.
  const p = spawn(cmd[0]!, cmd.slice(1), { cwd: o.cwd, env: { ...process.env, ...o.env }, stdio: ["ignore", file, file], detached: !WINDOWS, windowsHide: true });
  closeSync(file);
  children.add(p);
  const timer = o.limit ? setTimeout(() => kill(p), o.limit * 1000) : undefined;
  return new Promise((done, bad) => {
    p.on("error", bad);
    p.on("exit", (code) => {
      clearTimeout(timer);
      children.delete(p);
      done(code);
    });
  });
}
function kill(p: ChildProcess) {
  boxes(role);
  if (!p.pid) return;
  if (WINDOWS) sh(["taskkill", "/PID", String(p.pid), "/T", "/F"], { ok: true });
  else
    try {
      process.kill(-p.pid, "SIGKILL");
    } catch {} // it just ended
}
/** Removes the containers of this role, and of no other. */
function boxes(of: string) {
  if (!WINDOWS) return;
  const ids = sh(["docker", "ps", "-aq", "--filter", `label=kild.bombadil=${of}`], { ok: true }).out.split(/\s+/).filter(Boolean);
  if (ids.length) sh(["docker", "rm", "-f", ...ids], { ok: true });
}
function tidy() {
  if (!existsSync(own)) return;
  for (const p of children) kill(p);
  boxes(role);
  rmSync(own, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
}
for (const sig of ["SIGINT", "SIGTERM", "SIGHUP"] as const)
  process.on(sig, () => {
    tidy();
    process.exit(130);
  });

const alive = (pid: number) => {
  try {
    process.kill(pid, 0);
    return true;
  } catch {
    return false;
  }
};
/** Everything that runs touches its file or folder every few seconds, or after minutes when it waits for a download. */
const fresh = (path: string) => Date.now() - (statSync(path, { throwIfNoEntry: false })?.mtimeMs ?? 0) < 15 * 60_000;
const WATCH = join(STATE, "watch.json");
/** The watch of this machine, if it runs. Its file is touched every few seconds: a number alone may be another program's by now. */
function watcher(): { pid: number; since: string; on: string } | null {
  const w = json(WATCH);
  return w && alive(w.pid) && fresh(WATCH) ? w : null;
}
/** Whether that process is a watch and no other program: this one is going to be ended. */
function isWatch(pid: number) {
  const line = WINDOWS ? sh(["powershell", "-NoProfile", "-Command", `(Get-CimInstance Win32_Process -Filter "ProcessId=${pid}").CommandLine`], { ok: true }) : sh(["ps", "-o", "args=", "-p", String(pid)], { ok: true });
  return /run\.ts"? watching/.test(line.out);
}
const running = () => {
  const w = watcher();
  return w && isWatch(w.pid) ? w : null;
};
const WORK = join(STATE, "work");
/** The single runs there are, the oldest first. What one left that was killed is removed. */
function singles(): string[] {
  const all = (existsSync(WORK) ? readdirSync(WORK) : []).filter((d) => /^(once|again)-\d+$/.test(d));
  const live = all.filter((d) => alive(Number(d.split("-")[1])) && fresh(join(WORK, d)));
  for (const d of all.filter((d) => !live.includes(d))) {
    boxes(d);
    rmSync(join(WORK, d), { recursive: true, force: true });
  }
  const since = (d: string) => statSync(join(WORK, d), { throwIfNoEntry: false })?.birthtimeMs ?? 0;
  return live.sort((a, b) => since(a) - since(b) || a.localeCompare(b));
}
/** The watch lets every single run go first, and those wait for each other: there are never more than two browsers. */
async function turn() {
  for (let said = false; singles().some((d, _, all) => d !== role && (command === "watching" || all.indexOf(d) < all.indexOf(role))); said = true) {
    if (!said) say("waiting for a single run to end");
    await new Promise((r) => setTimeout(r, 2000));
  }
}

// ---------------------------------------------------------------- the browser

const dockerfile = readFileSync(join(HERE, "Dockerfile"), "utf8");
const CHROME = /CHROME=([\d.]+)/.exec(dockerfile)![1]!;
const image = `${IMAGE}:${createHash("sha256").update(dockerfile).digest("hex").slice(0, 12)}`;
let chrome = process.env.CHROME ?? "";

function prepareBrowser() {
  if (WINDOWS) {
    const up = sh(["docker", "version", "--format", "{{.Server.Os}}"], { ok: true });
    if (!up.ok) fail("Docker does not answer", "There is no Bombadil for Windows, so it runs in a Linux container", "start Docker Desktop, wait until it says Engine running, then run this again");
    if (up.out !== "linux") fail("Docker runs Windows containers", "Bombadil is a Linux program", "right-click Docker's icon in the tray and choose Switch to Linux containers");
    if (sh(["docker", "image", "inspect", image], { ok: true }).ok) return;
    say(`building ${image} with Chrome ${CHROME}, once, about 2 minutes`);
    const r = spawnSync("docker", ["build", "-q", "-t", image, "-"], { input: dockerfile, encoding: "utf8", windowsHide: true });
    if (r.status !== 0) fail("The image with the browser could not be built", r.stderr.trim().slice(-500), "check the internet connection and Docker's free space, then run this again");
    return;
  }
  if (platform() === "darwin" && arch() === "x64") fail("There is no Bombadil for Intel Macs", "It is made for Apple silicon and Linux", "run it on another machine");
  if (chrome) {
    if (!existsSync(chrome)) fail(`There is no browser at ${chrome}`, "CHROME says so", "correct CHROME, or unset it and one is downloaded");
    return;
  }
  const os = platform() === "darwin" ? "mac-arm64" : arch() === "arm64" ? "linux-arm64" : "linux64";
  const dir = join(STATE, `chrome-${CHROME}`);
  chrome = join(dir, `chrome-headless-shell-${os}`, "chrome-headless-shell");
  if (existsSync(chrome)) return;
  say(`downloading Chrome ${CHROME}, once`);
  const zip = join(own, "chrome.zip");
  const r = sh(["curl", "-fsSLo", zip, `https://storage.googleapis.com/chrome-for-testing-public/${CHROME}/${os}/chrome-headless-shell-${os}.zip`], { ok: true });
  if (!r.ok) fail("Chrome could not be downloaded", r.err, "check the internet connection, or set CHROME to a chrome-headless-shell you have");
  const want = new RegExp(`SHA256_${os.replace("-", "_").toUpperCase()}=(\\w+)`).exec(dockerfile)![1];
  if (createHash("sha256").update(readFileSync(zip)).digest("hex") !== want) fail("The downloaded Chrome is not the one it should be", "Its checksum is not the one in web/bombadil/Dockerfile", "run this again; if it stays, a proxy changes downloads");
  const u = sh(["unzip", "-q", zip, "-d", join(own, "chrome")], { ok: true });
  if (!u.ok) fail("Chrome could not be unpacked", u.err, "install unzip, for example with sudo apt install unzip");
  renameSync(join(own, "chrome"), dir);
}

/** Runs bombadil; then every trace in `traces` is also there as JSON lines. 0: nothing found, 2: a violation, 1: an error. */
async function bombadil(args: string[], traces: string, limit: number) {
  const bin = join(own, "spec/node_modules/@antithesishq/bombadil/binaries", `bombadil-${WINDOWS ? "linux-x64" : `${platform()}-${arch()}`}`);
  // The page has to be on localhost: only there a browser gives it everything (the clipboard), and the host is elsewhere.
  const tunnel = WINDOWS ? `socat TCP-LISTEN:${port},fork,reuseaddr TCP:host.docker.internal:${port} & ` : "";
  const script = `${tunnel}t=$(mktemp -d); cp "$BIN" "$t/b"; chmod +x "$t/b"; cd "$t"; ./b "$@"; c=$?; for f in "$TRACES"/*.bin; do [ -e "$f" ] && ./b trace --json "$f" >"$f.json" 2>/dev/null; done; rm -rf "$t"; exit $c`;
  const env = { BIN: inBox(bin), TRACES: inBox(traces) };
  const log = join(own, "bombadil.log");
  const cmd = WINDOWS
    ? ["docker", "run", "--rm", "--name", `${IMAGE}-${role}`, "--label", `kild.bombadil=${role}`, "--cpus", set("cpus"), "--memory", set("memory"), "--memory-swap", set("memory"), "--shm-size", "512m", "-v", `${STATE}:/state`, ...Object.entries(env).flatMap(([k, v]) => ["-e", `${k}=${v}`]), image, "sh", "-c", script, "sh", ...args]
    : ["sh", "-c", script, "sh", ...args];
  gaveWay = false;
  const code = await run(cmd, log, { env: { ...env, CHROME: chrome, ...(WINDOWS ? {} : { TMPDIR: scratch("tmp") }) }, limit });
  if (gaveWay) throw new Error(`gave way to a single run`);
  if (code !== null && code !== 0 && code !== 2 && !readdirSync(traces).some((f) => f.endsWith(".bin"))) throw new Error(`Bombadil ended with ${code}: ${tail(log)}`);
  return code;
}
const OPTIONS = ["--chrome-variant", "headless-shell", "--no-sandbox", "--width", "1440", "--height", "900", "--no-screenshots"];
const PLAIN = ["--instrument-javascript", ""];
const page = (start: string, seed: number) => `http://localhost:${port}${start}${start.includes("?") ? "&" : "?"}mock=1&mockSeed=${seed}&mockSetting=ui.feedback.order_wait:${seconds("order-wait") * 1000}`;
const spec = () => inBox(join(own, "spec/spec.ts"));

// ---------------------------------------------------------------- the app under test

let tree = "";
let dist = "";
let port = 0;
/** The app that did not build: the same code does not build a minute later either, and others wait for the lock. */
let broken = { app: "", at: 0, why: "" };
const checkout = set("dir") || (!set("ref") && !/^watch/.test(command) ? ROOT : "");
const target = () => checkout || set("ref") || "master";

/** What the app is built from: web/, and what it takes from sdk/ (src/workflows/Empty.tsx). */
const PARTS = ["web", "sdk"];
/** The code as it is now, as a git tree, and a name for the parts of the app. What is not committed goes into an index and objects of our own: nothing changes in that checkout. */
function treeNow(): { tree: string; top: string; env: Record<string, string> } {
  const named = (top: string, env: Record<string, string>) => ({ top, env, tree: createHash("sha1").update(sh(["git", "ls-tree", top, "--", ...PARTS], { env }).out).digest("hex") });
  const dir = checkout;
  if (!dir) {
    const r = sh(["git", "rev-parse", "--verify", "-q", `${target()}:web`], { ok: true });
    if (!r.ok) fail(`There is no ${target()} with a web folder`, "git does not know it", "name a branch or commit with --ref, or a checkout with --dir");
    return named(sh(["git", "rev-parse", `${target()}^{tree}`]).out, {});
  }
  const git = sh(["git", "-C", dir, "rev-parse", "--absolute-git-dir", "--show-toplevel"], { ok: true });
  if (!git.ok) fail(`${dir} is no checkout`, "git does not know it", "give --dir one of those that `git worktree list` shows");
  const [gitDir, top] = git.out.split(/\r?\n/) as [string, string];
  mkdirSync(join(own, "objects"), { recursive: true });
  const index = join(own, "index");
  cpSync(join(gitDir, "index"), index);
  const env = { GIT_INDEX_FILE: index, GIT_OBJECT_DIRECTORY: join(own, "objects"), GIT_ALTERNATE_OBJECT_DIRECTORIES: join(GIT, "objects") };
  sh(["git", "-C", top, "add", "-A", ...PARTS], { env });
  return named(sh(["git", "-C", top, "write-tree"], { env }).out, env);
}

/** Puts the newest app and properties in place. Returns whether anything changed. */
async function refresh(): Promise<boolean> {
  const next = treeNow();
  if (next.tree === tree && existsSync(dist)) return false;
  const unpack = (what: string, to: string, ...parts: string[]) => {
    rmSync(to, { recursive: true, force: true });
    mkdirSync(to, { recursive: true });
    const tar = join(own, "web.tar");
    sh(["git", "archive", "-o", tar, what, ...parts], { env: next.env });
    sh(["tar", "-xf", "../web.tar"], { cwd: to });
    rmSync(tar);
  };
  const install = (dir: string) => {
    const r = sh(["bun", "install", "--frozen-lockfile", "--ignore-scripts"], { cwd: dir, ok: true });
    if (!r.ok) throw new Error(`bun install in ${dir}: ${r.err.slice(-500)}`);
  };
  const spec = sh(["git", "rev-parse", "--verify", "-q", `${next.top}:web/bombadil`], { env: next.env, ok: true });
  if (!spec.ok) fail(`${target()} has no web/bombadil`, "It is older than Bombadil here", "take a newer branch or commit");
  unpack(spec.out, join(own, "spec"));
  install(join(own, "spec"));

  // The app is the rest of web/: a change of a property alone builds nothing.
  const parts = sh(["git", "ls-tree", next.top, "--", "web/", ...PARTS.slice(1)], { env: next.env }).out.split("\n").filter((l) => !l.endsWith("\tweb/bombadil"));
  const maps = yes("coverage");
  const app = join(STATE, "apps", createHash("sha256").update(parts.join("\n")).digest("hex").slice(0, 12) + (maps ? "-maps" : ""));
  if (broken.app === app && Date.now() - broken.at < 3600_000) throw new Error(broken.why);
  if (!existsSync(app)) {
    space();
    const all = join(own, "src");
    const src = join(all, "web");
    unpack(next.top, all, ...PARTS.filter((p) => sh(["git", "rev-parse", "--verify", "-q", `${next.top}:${p}`], { env: next.env, ok: true }).ok));
    install(src);
    say(`building the app of ${target()} (${next.tree.slice(0, 9)})`);
    // One heavy command at a time on this machine, as for everybody.
    const heavy = process.env.CI ? [] : ["bash", posix(join(ROOT, "scripts/heavy.sh"))];
    const log = join(own, "build.log");
    const code = await run([...heavy, "bun", "node_modules/vite/bin/vite.js", "build"], log, { cwd: src, env: { KILD_SOURCEMAPS: maps ? "1" : "0" } });
    if (code !== 0) {
      broken = { app, at: Date.now(), why: `The app of ${target()} does not build: ${firstError(log)}` };
      throw new Error(broken.why);
    }
    mkdirSync(join(STATE, "apps"), { recursive: true });
    if (!existsSync(app)) renameSync(join(src, "dist"), app);
    rmSync(all, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
  }
  utimesSync(app, new Date(), new Date());
  [tree, dist] = [next.tree, app];
  save(join(own, "app"), app);
  const used = new Set(readdirSync(WORK).map((d) => tail(join(WORK, d, "app"))));
  const apps = readdirSync(join(STATE, "apps")).map((a) => join(STATE, "apps", a)).sort((a, b) => statSync(b).mtimeMs - statSync(a).mtimeMs);
  for (const old of apps.slice(3)) if (!used.has(old)) rmSync(old, { recursive: true, force: true });
  return true;
}

const TYPES: Record<string, string> = { ".html": "text/html; charset=utf-8", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".woff2": "font/woff2", ".json": "application/json", ".webmanifest": "application/manifest+json", ".wasm": "application/wasm", ".png": "image/png" };
async function serve() {
  const first = number("port", 1024, 65525);
  for (port = first; port < first + 10; port++) {
    const server = createServer(async (req, res) => {
      let path = "/..";
      try {
        path = decodeURIComponent(new URL(req.url!, "http://x").pathname);
      } catch {} // an address that is none gets the app, which says so
      const body = path === "/" || path.includes("..") ? null : await readFile(join(dist, path)).catch(() => null);
      if (!body && /^\/(assets|v1)\//.test(path)) return void res.writeHead(404).end("Not found");
      res.writeHead(200, { "Content-Type": TYPES[body ? extname(path) : ".html"] ?? "application/octet-stream" }).end(body ?? (await readFile(join(dist, "index.html"))));
    });
    const ok = await new Promise((r) => server.once("error", () => r(false)).listen(port, "127.0.0.1", () => r(true)));
    if (ok) return;
  }
  fail(`The ports ${first} to ${first + 9} are in use`, "The app is served on one of them", "stop what uses them, or choose others with --port");
}

// ---------------------------------------------------------------- what was found

interface Finding {
  name: string;
  property: string;
  sentence: string;
  start: string;
  seed: number;
  steps: string[];
  /** The steps were made fewer, which also means that they repeat it. */
  short: boolean;
  first: string;
  last: string;
  times: number;
  /** web/ of the last look at it, and that it did not repeat there. */
  tree: string;
  gone: boolean;
  /** Somebody tried to make its steps fewer. */
  tried?: boolean;
}
let findings: Finding[] = [];
const traceOf = (f: Finding) => join(home, "found", f.name, "trace.bin");

const KEYS: Record<number, string> = { 8: "Backspace", 9: "Tab", 13: "Enter", 27: "Esc", 32: "Space", 37: "Left", 38: "Up", 39: "Right", 40: "Down", 46: "Delete", 191: "/" };
function describe(action: any): string {
  if (typeof action === "string") return action;
  const [kind, a] = Object.entries<any>(action ?? { Nothing: {} })[0]!;
  const f = a.fingerprint;
  const where = f ? `${f.role ?? f.tag} “${(f.accessible_name ?? f.text_content ?? f.placeholder ?? f.id ?? "").trim().replace(/\s+/g, " ").slice(0, 60)}”` : "";
  if (kind === "Custom") return `${a.name}(${a.arguments.join(", ")})`;
  if (kind === "PressKey") return `press ${[a.ctrl && "Ctrl", a.alt && "Alt", a.shift && "Shift", a.meta && "Meta", KEYS[a.code] ?? String.fromCharCode(a.code)].filter(Boolean).join("+")}`;
  if (kind === "TypeText") return `type “${a.text}”`;
  if (kind === "SetViewport") return `window ${a.width} × ${a.height}`;
  return `${kind.toLowerCase()} ${where || JSON.stringify(a)}`;
}

/** What our property said, or what the browser threw. */
function sentenceOf(state: any, name: string): string {
  const of = (n: string) => state.metadata.snapshots.findLast((s: any) => s.name === n)?.value;
  const said = of(`=${name}`);
  if (typeof said === "string") return said;
  const errors = of(name === "noConsoleErrors" ? "consoleErrors" : "uncaughtExceptions");
  return JSON.stringify(Array.isArray(errors) ? errors.at(-1) : (errors ?? "")).slice(0, 500);
}
/** Two that differ only in numbers, ids, what is in brackets and where an exception came from (every build has other names) are the same fault. */
const same = (v: { property: string; sentence: string }) => `${v.property} ${v.sentence.replace(/(\\n|\n)\s*at .*/s, "").replace(/ \((?!reading )[^()]*\)/g, "").replace(/\d+/g, "#").replace(/_[a-z0-9#]+/g, "_")}`.slice(0, 160);

/** Faults somebody knows and nobody has mended yet: what `same` says, or how it begins, and where that is written down. They are shown and fail nothing. */
const KNOWN: Record<string, string> = JSON.parse(readFileSync(join(HERE, "known.json"), "utf8"));
const known = (f: { property: string; sentence: string }) => Object.entries(KNOWN).find(([k]) => same(f).startsWith(k))?.[1] ?? (set("show-only").split(",").includes(f.property) ? "it fails no run here (--show-only)" : undefined);

/** The app was there, and not an empty page. */
const ready = (s: any) => s.metadata.snapshots.some((x: any) => x.name === "ready" && x.value);
function read(trace: string) {
  const text = existsSync(`${trace}.json`) ? readFileSync(`${trace}.json`, "utf8") : "";
  const states = text.split("\n").filter(Boolean).map((l) => JSON.parse(l)).filter((s) => s.metadata);
  const found = new Map<string, { property: string; sentence: string; steps: string[] }>();
  const steps = (upTo: number) => states.slice(1, upTo + 1).map((x) => describe(x.metadata.action)).filter((x) => !/^(arrive|look)\(/.test(x));
  states.forEach((s, i) => {
    for (const { name } of s.metadata.violations ?? []) {
      const v = { property: name, sentence: sentenceOf(s, name), steps: steps(i) };
      if (!found.has(same(v))) found.set(same(v), v);
    }
  });
  return { states, found, steps: steps(states.length) };
}

/** Written beside and then moved: who reads it never sees half. */
function save(file: string, text: string) {
  writeFileSync(`${file}.new`, text);
  renameSync(`${file}.new`, file);
}
function report(extra = "") {
  const list = findings.toSorted((a, b) => Number(a.gone) - Number(b.gone) || Number(!!known(a)) - Number(!!known(b)) || b.last.localeCompare(a.last));
  const entry = (f: Finding) => {
    const cut = Math.max(0, f.steps.length - 12);
    const state = [`begins on ${f.start} with seed ${f.seed}`, `seen ${f.times}×, last ${f.last.slice(0, 16).replace("T", " ")}`, known(f) && `known: ${known(f)}`, f.gone ? "the newest build does NOT repeat it, maybe fixed" : f.tree !== tree && "not tried on the newest build yet", !f.short && "these steps may not be the fewest"];
    return [``, `## ${f.name}`, `${f.property}: ${f.sentence}`, `  ${state.filter(Boolean).join("; ")}`, ...(cut ? [`  (${cut} steps before these)`] : []), ...f.steps.slice(cut).map((s, i) => `  ${cut + i + 1}. ${s}`)];
  };
  const text = [
    `Bombadil on ${target()}, web/ ${tree.slice(0, 9)}, ${now().slice(0, 16).replace("T", " ")} UTC${extra}`,
    list.length ? `${list.filter((f) => !f.gone).length} different violations. What each property means: web/bombadil/*.ts. Repeat one: bun web/bombadil/run.ts again NAME [--dir your/worktree]` : "No violation.",
    ...list.flatMap(entry),
    "",
  ].join("\n");
  save(join(home, "findings.json"), JSON.stringify(findings, null, 1));
  save(join(home, "FOUND.txt"), text);
  return text;
}
const drop = (f: Finding) => {
  findings = findings.filter((x) => x !== f);
  rmSync(join(home, "found", f.name), { recursive: true, force: true });
};

const scratch = (name: string) => {
  const dir = join(own, name);
  rmSync(dir, { recursive: true, force: true });
  mkdirSync(dir, { recursive: true });
  return dir;
};

const unlessGaveWay = (e: unknown) => {
  if (gaveWay) throw e;
};

/** Finds fewer steps to the same fault, and keeps those. */
async function shorten(f: Finding) {
  if (!seconds("shrink")) return;
  f.tried = false;
  const dir = scratch("small");
  cpSync(traceOf(f), join(own, "long.bin"));
  const small = join(dir, "small.bin");
  await bombadil(["browser", "shrink", ...OPTIONS, ...PLAIN, "--trace", inBox(join(own, "long.bin")), "--property", f.property, "--time-limit", set("shrink"), "--output-path", inBox(small), page(f.start, f.seed), spec()], dir, seconds("shrink") + seconds("repeat") * 3).catch(unlessGaveWay); // it also ends with an error when nothing repeats it
  f.tried = true;
  const hit = read(small).found.get(same(f)); // it may have kept the property and lost this fault
  if (!hit) return;
  Object.assign(f, { steps: hit.steps, short: true });
  cpSync(small, traceOf(f));
}

/** How many steps the last `repeats` got through: where one is not there any more it ends. */
let done = 0;
/** Does the same steps on the app as it is now. */
async function repeats(f: Finding, trace = traceOf(f)) {
  const dir = scratch("again");
  cpSync(trace, join(own, "long.bin"));
  const out = join(dir, "again.bin");
  await bombadil(["browser", "test", ...OPTIONS, ...PLAIN, "--reproduce", inBox(join(own, "long.bin")), "--output-path", inBox(out), page(f.start, f.seed), spec()], dir, seconds("repeat")).catch(unlessGaveWay); // steps that are no longer there are an error
  const { states, found, steps } = read(out);
  done = steps.length;
  if (!states.some(ready)) throw new Error(`The steps of ${f.name} could not be repeated: ${tail(join(own, "bombadil.log"))}`);
  return found.get(same(f)) ?? null;
}

// ---------------------------------------------------------------- one round

/** Where browsers begin: what lies deep in the app is reached at once, not by luck. */
const STARTS = [
  "/", "/p/prj_example/e/env_staging", "/settings", "/p/prj_example/e/env_prod?sel=res_web", "/p/prj_example/e/env_staging?sel=res_pg&tab=data", "/components", "/p/prj_example/e/env_prod/metrics", "/?mockState=setup",
  "/p/prj_sidequest/e/env_sq?sel=res_pumpkin&dep=dep_pumpkin_1:runtime", "/p/prj_example/errors", "/p/prj_example/e/env_prod?sel=res_web&tab=variables", "/settings/nodes", "/new", "/settings/backups", "/p/prj_example/e/env_prod?sel=res_redis&tab=data",
  "/p/prj_example/dashboards", "/p/prj_example/e/env_prod/sandboxes", "/p/prj_example/e/env_prod?sel=res_web&tab=settings", "/p/prj_example/automations", "/tokens", "/templates", "/p/prj_example/e/env_staging?sel=res_pg&tab=settings",
  "/p/prj_sidequest/e/env_sq", "/settings/cache", "/p/prj_example/monitors", "/audit", "/p/prj_example/e/env_prod/coding", "/team", "/p/prj_example/traces", "/doctor", "/p/prj_example/webhooks", "/settings/mcp", "/p/prj_example/e/env_staging?sel=res_pg&tab=files",
  "/p/prj_example/devboxes", "/flags", "/components/browse", "/p/prj_example/egress", "/notifications", "/capacity", "/settings/instances", "/p/prj_example/certificates", "/settings/updates", "/?mockState=signedout", "/p/prj_example/e/env_prod?sel=bkt_media", "/p/prj_example/e/env_prod?sel=res_vm_old",
  "/p/prj_sidequest/e/env_edge?sel=res_hook&tab=code", "/p/prj_sidequest/e/env_edge?sel=res_flags", "/p/prj_sidequest/e/env_edge?sel=res_jobs", "/p/prj_sidequest/e/env_edge?sel=res_docs", "/p/prj_example/e/env_prod?sel=res_web&tab=analytics", "/p/prj_example/workflows", "/p/prj_example/e/env_staging?sel=res_api&tab=workflows",
];
const pages = new Map<string, number>();
/** With --coverage yes: the blocks of code that ran, and the folder of every one that the browser loaded. */
const blocks = new Set<number>();
const folders = new Map<number, string>();
function coverage() {
  const by = new Map<string, { ran: number; all: number }>();
  for (const [id, folder] of folders) {
    const f = by.get(folder) ?? { ran: 0, all: 0 };
    by.set(folder, { ran: f.ran + Number(blocks.has(id)), all: f.all + 1 });
  }
  const line = (name: string, { ran, all }: { ran: number; all: number }) => `${String(Math.round((ran / all) * 100)).padStart(4)} %  ${String(all - ran).padStart(6)} of ${String(all).padStart(6)} did not run  ${name}`;
  const sum = [...by.values()].reduce((a, b) => ({ ran: a.ran + b.ran, all: a.all + b.all }), { ran: 0, all: 0 });
  return [line("everything that was loaded", sum), ...[...by].sort((a, b) => b[1].all - b[1].ran - (a[1].all - a[1].ran)).map(([n, f]) => line(n, f)), ""].join("\n");
}

async function round(seed: number, time: number) {
  // Git Bash makes C:/Program Files/Git/settings of /settings, and P:/prj of /p/prj.
  const start = set("start").replace(/^[A-Za-z]:.*?\/Git(?=\/)/, "").replace(/^([A-Za-z]):(?=\/)/, (_, d) => `/${d.toLowerCase()}`).replace(/^(?=[^/])/, "/") || STARTS[(seed - 1) % STARTS.length]!;
  const dir = scratch("runs");
  const watch = yes("coverage") ? ["--instrument-javascript", "files", "--coverage-symbols", inBox(join(dir, "symbols.jsonl"))] : PLAIN;
  await bombadil(["browser", "fuzz", ...OPTIONS, ...watch, "--parallelism", String(number("browsers", 1, 2)), "--time-limit-fuzz", `${time}s`, "--time-limit-run", `${Math.min(seconds("run"), time)}s`, "--output-path", inBox(join(dir, "run.bin")), page(start, seed), spec()], dir, time + 120);
  const table = join(dir, "symbols.jsonl");
  if (existsSync(table))
    for (const l of readFileSync(table, "utf8").split("\n")) {
      const b = l && JSON.parse(l);
      const folder = /^(?:.*\/)?(src\/[^/]+)/.exec(b?.source ?? "")?.[1];
      if (folder) folders.set(b.id, folder);
    }
  let count = 0;
  let more = 0;
  for (const t of readdirSync(dir).filter((f) => f.endsWith(".bin"))) {
    const { states, found } = read(join(dir, t));
    count += states.filter(ready).length;
    for (const s of states) {
      const p = new URL(s.metadata.state.url).pathname.replace(/_[a-z0-9]+/g, "_");
      pages.set(p, (pages.get(p) ?? 0) + 1);
      for (const b of s.metadata.state.branches ?? []) blocks.add(b);
    }
    for (const [key, v] of found) {
      const old = findings.find((f) => same(f) === key);
      if (old) {
        Object.assign(old, { last: now(), times: old.times + 1, tree, gone: false });
        continue;
      }
      const f: Finding = { name: `${v.property}-${createHash("sha256").update(key).digest("hex").slice(0, 6)}`, ...v, start, seed, short: false, first: now(), last: now(), times: 1, tree, gone: false };
      mkdirSync(dirname(traceOf(f)), { recursive: true });
      cpSync(join(dir, t), traceOf(f));
      findings.push(f);
      more++;
    }
  }
  if (!count) throw new Error(`The browser showed nothing of ${start}: ${tail(join(own, "bombadil.log"))}`);
  say(`${start}, seed ${seed}: ${count} states, ${more} new`);
  return count;
}

// ---------------------------------------------------------------- commands

function begin() {
  for (const n of ["time", "round", "run", "shrink", "repeat", "rest", "forget"] as const) seconds(n);
  number("browsers", 1, 2), number("port", 1024, 65525), number("keep", 1, 1000), number("recheck", 0, 1000);
  if (set("seed")) number("seed", 1, 1e9);
  if (Math.min(seconds("time"), seconds("round"), seconds("run")) < 15) fail("That is too short", "A browser needs 15 s to get anywhere", "give --time, --round and --run at least 15s each");
  mkdirSync(own, { recursive: true });
  space();
  prepareBrowser();
}

async function once(): Promise<number> {
  begin();
  setInterval(() => existsSync(own) && utimesSync(own, new Date(), new Date()), 2000);
  await refresh();
  await turn();
  rmSync(home, { recursive: true, force: true }); // not before: the run before this one is still writing there
  mkdirSync(home, { recursive: true });
  await serve();
  const out = () => set("out") && cpSync(home, resolve(set("out")), { recursive: true });
  const total = seconds("time");
  const wrong = () => findings.filter((f) => !known(f)).length;
  const first = () => yes("stop-at-first") && wrong() > 0;
  const each = set("start") ? total : Math.min(total, seconds("round"));
  let count = 0;
  let seed = Number(set("seed") || 1);
  for (let left = total; left >= 15 && !first(); left -= each) {
    count += await round(seed++, Math.min(each, left));
    report(", not done yet");
    out();
  }
  if (findings.length && seconds("shrink")) say(`making the steps of ${findings.length} fewer, at most ${set("shrink")} each`);
  for (const f of findings) if (!known(f)) await shorten(f);
  console.log(`\n${report()}`);
  say(`${count} states on ${pages.size} pages: ${[...pages].sort((a, b) => b[1] - a[1]).slice(0, 15).map(([p, n]) => `${p} ${n}`).join(", ")}`);
  if (yes("coverage")) {
    save(join(home, "coverage.txt"), coverage());
    say(`code that ran, by folder (${join(home, "coverage.txt")}):\n${coverage().split("\n").slice(0, 8).join("\n")}`);
  }
  out();
  return wrong() ? 2 : 0;
}

async function again(): Promise<number> {
  const all = [STATE, join(STATE, "once")].flatMap((d) => ((json(join(d, "findings.json")) ?? []) as Finding[]).map((f) => ({ f, trace: join(d, "found", f.name, "trace.bin") })));
  const hit = all.find((x) => x.f.name === words[0]);
  if (!hit) fail(`There is no violation ${words[0] ?? "without a name"}`, all.length ? `There are ${all.map((x) => x.f.name).join(", ")}` : "Nothing was found yet", "copy a name from FOUND.txt");
  begin();
  setInterval(() => existsSync(own) && utimesSync(own, new Date(), new Date()), 2000);
  await refresh();
  await turn();
  await serve();
  const v = await repeats(hit.f, hit.trace);
  console.log(v ? `Still there on ${target()}:\n${v.property}: ${v.sentence}` : `Not repeated on ${target()}${done < hit.f.steps.length ? `, but only ${done} of ${hit.f.steps.length} steps could be done: the next one is not there. That says nothing of the fault` : `, and all ${done} steps were done: fixed, or it does not happen every time`}.\n${hit.f.steps.map((s, i) => `  ${i + 1}. ${s}`).join("\n")}`);
  return v ? 2 : 0;
}

async function watching() {
  const since = now();
  // Of two that were started in the same moment the later one stays. The other leaves at once: the folder is not its own.
  if (!watcher()) save(WATCH, JSON.stringify({ pid: process.pid, since, on: target() }));
  await new Promise((r) => setTimeout(r, 1000));
  if (watcher()?.pid !== process.pid) process.exit(0);
  rmSync(own, { recursive: true, force: true });
  boxes(role); // of one that was killed
  setInterval(() => {
    if (json(WATCH)?.pid !== process.pid) {
      for (const p of children) kill(p); // somebody removed the folder, or another watch has it
      process.exit(0);
    }
    try {
      utimesSync(WATCH, new Date(), new Date());
      const browsers = [...children].filter((p) => p.spawnargs.includes(spec()));
      if (browsers.length && singles().length) {
        gaveWay = true;
        browsers.forEach(kill);
      }
    } catch {} // it is being stopped
  }, 2000);
  const sleep = (s: number) => new Promise((r) => setTimeout(r, s * 1000));
  const seeds = join(STATE, "seed");
  let seed = Number(set("seed") || tail(seeds) || 1);
  findings = json(join(home, "findings.json")) ?? [];
  let served = false;
  let rounds = 0;
  for (let wait = 5; ; ) {
    try {
      await turn();
      begin();
      if (await refresh()) {
        if (!served) await serve();
        served = true;
      }
      for (const f of findings.filter((f) => f.tree !== tree).slice(0, number("recheck", 0, 1000))) {
        const v = await repeats(f).catch((e) => (unlessGaveWay(e), say(String(e.message)), undefined)); // it could not look: that says nothing of the fault
        Object.assign(f, { tree, gone: v === undefined ? f.gone : !v });
      }
      await round(seed, seconds("round"));
      writeFileSync(seeds, String(++seed));
      report(`, ${++rounds} rounds since ${since.slice(0, 16).replace("T", " ")}`);
      for (const f of findings.filter((f) => !f.short && !f.tried && !f.gone)) await shorten(f);
      for (const f of findings.filter((f) => f.gone && Date.now() - Date.parse(f.last) > seconds("forget") * 1000)) drop(f);
      for (const f of findings.toSorted((a, b) => b.last.localeCompare(a.last)).slice(number("keep", 1, 1000))) drop(f);
      report(`, ${rounds} rounds since ${since.slice(0, 16).replace("T", " ")}`);
      wait = 5;
      await sleep(seconds("rest"));
    } catch (e) {
      // Docker was restarted, the branch does not build, the disk is full: it says so and tries again, less and less often.
      if (singles().length) continue;
      say(String((e as Error).message));
      writeFileSync(join(STATE, "trouble.txt"), `${now()} ${(e as Error).message}\n`);
      await sleep((wait = Math.min(wait * 2, 600)));
      continue;
    }
    rmSync(join(STATE, "trouble.txt"), { force: true });
  }
}

function status() {
  const w = running();
  console.log(w ? `The watch runs since ${w.since.slice(0, 16).replace("T", " ")} UTC on ${w.on} (process ${w.pid}).` : "The watch does not run. Start it: just bombadil-watch");
  if (tail(join(STATE, "trouble.txt"))) console.log(`Its last try failed: ${tail(join(STATE, "trouble.txt"))}`);
  for (const f of [join(STATE, "FOUND.txt"), join(STATE, "once/FOUND.txt")]) if (existsSync(f)) console.log(`${f}\n  ${readFileSync(f, "utf8").split("\n").slice(0, 2).join("\n  ")}`);
}

async function watch() {
  const w = running();
  if (w) {
    console.log(`It runs already, on ${w.on}. To test something else, stop it first: just bombadil-stop`);
    return status();
  }
  begin();
  treeNow();
  const log = openSync(join(STATE, "watch.log"), "w");
  const flags = Object.entries({ ...given, ...(set("dir") ? { dir: resolve(set("dir")) } : {}) }).flatMap(([k, v]) => [`--${k}=${v}`]);
  const p = spawn(process.execPath, [join(HERE, "run.ts"), "watching", ...flags], { cwd: ROOT, detached: true, stdio: ["ignore", log, log], windowsHide: true });
  p.unref();
  for (let i = 0; i < 50 && watcher()?.pid !== p.pid; i++) await new Promise((r) => setTimeout(r, 100));
  if (!watcher()) fail("The watch did not start", tail(join(STATE, "watch.log")) || "It ended at once", "run `just bombadil` to see the same in front of you");
  console.log(`The watch runs on ${target()}.\n  What it finds: ${join(STATE, "FOUND.txt")}\n  What it does:  ${join(STATE, "watch.log")}\n  Stop it:       just bombadil-stop`);
}

async function stop() {
  const w = running();
  if (everything && singles().length) fail("A single run is under way", "--all would take away what it works with", "wait until it is done, or stop it with Ctrl+C");
  if (w) {
    if (WINDOWS) sh(["taskkill", "/PID", String(w.pid), "/T", "/F"], { ok: true });
    else process.kill(w.pid, "SIGTERM");
    for (let i = 0; i < 100 && alive(w.pid); i++) await new Promise((r) => setTimeout(r, 100));
  }
  boxes("watch");
  const gone = everything ? [STATE] : [WATCH, join(STATE, "work", "watch"), ...(singles().length ? [] : [join(STATE, "apps")]), join(STATE, "trouble.txt")];
  for (const p of gone) rmSync(p, { recursive: true, force: true, maxRetries: 20, retryDelay: 250 });
  if (everything && WINDOWS) for (const t of sh(["docker", "images", IMAGE, "--format", "{{.Repository}}:{{.Tag}}"], { ok: true }).out.split(/\s+/).filter(Boolean)) sh(["docker", "rmi", t], { ok: true });
  console.log(`${w ? "Stopped" : "It did not run"}. ${everything ? "Everything it had is gone." : `What it found is still in ${STATE}; --all removes that and the browser too.`}`);
}

const USAGE = `Bombadil on Kild's web app with demo data. How to read and write properties: docs/14-dev-release.md, "Bombadil".

  once         one run; ends with 2 when something is wrong
  watch        goes on in the background, and builds again when the code changed
  status       whether the watch runs, and what was found
  again NAME   repeats a violation on the code as it is now
  stop         ends the watch; --all also removes what was found and the browser

Settings, as --name value or KILD_BOMBADIL_NAME:
${Object.entries(SETTINGS).map(([n, [d, text]]) => `  --${n.padEnd(14)} ${text}${d ? ` (${d})` : ""}`).join("\n")}`;

let code = 0;
try {
  mkdirSync(STATE, { recursive: true });
  const commands: Record<string, () => unknown> = { once, watch, watching, status, again, stop, help: () => console.log(USAGE) };
  if (unknown) fail(`There is no --${unknown}`, "It is not a setting of this script", "`bun web/bombadil/run.ts` lists them");
  if (!commands[command]) fail(`There is no command ${command}`, "It is not one of this script", "`bun web/bombadil/run.ts` lists them");
  code = Number((await commands[command]()) ?? 0);
} catch (e) {
  console.error(e instanceof Stop ? e.message : `bombadil: ${(e as Error).stack}`);
  code = 1;
}
tidy();
process.exit(code);
