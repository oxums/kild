// 200 runs of a workflow on a real Kild with real containers. Meanwhile Kild and the app are killed again and
// again, the machine loses its power once, and a new version of the app comes in the middle, under the tag that
// the old one has. Then it is counted: no run is lost, no finished step ran again, and every run stayed in the
// code it began with. At last, what 1 000 runs cost that only sleep.
//
//   just test-workflows     on Linux with Docker. CI does it in the job workflows
//
// CRASH_SEED (default 1) decides when and what is killed. The rest depends on how fast everything is, so two
// tests with the same seed are alike and not the same. CRASH_APP (ts, python or go) is the language of the app.
import { $ } from "bun";

const { KILD_MACHINE: machine, KILD_TOKEN, CRASH_SEED = "1", CRASH_APP = "ts" } = process.env;
let url = process.env.KILD_URL!; // another one after the power was cut
const RUNS = 200, IMAGE = "127.0.0.1:5100/kild/crash:1", STEPS = ["reserve", "charge", "mail", "ship"];

const began = Date.now();
const log = (text: string) => console.log(`${((Date.now() - began) / 1000).toFixed(1).padStart(6)} s  ${text}`);

// ---- chance, the same for the same seed (mulberry32) ----

let state = Number(CRASH_SEED);
const random = () => {
  state = (state + 0x6d2b79f5) | 0;
  let t = Math.imul(state ^ (state >>> 15), 1 | state);
  t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
  return ((t ^ (t >>> 14)) >>> 0) / 2 ** 32;
};
const between = (a: number, b: number) => a + random() * (b - a);

// ---- what the app says, in the order it comes ----

interface Note { kind: string; n: number; step: string; version: string; what: string; replica: string; at: number }
const notes: Note[] = [], times = new Map<string, number>();
let moved = began, still = 0; // when version one last did something, and the longest time in which it did nothing though it was paid
let onStep: ((replica: string) => void) | undefined;
const notebook = Bun.serve({
  hostname: "0.0.0.0", port: 0,
  async fetch(request) {
    const [kind, n, step, version, what, replica] = (await request.text()).split(" ") as [string, string, string, string, string, string];
    notes.push({ kind, n: Number(n), step, version, what, replica, at: Date.now() });
    if (version === "one") moved = Date.now();
    if (kind !== "ran") return new Response();
    const time = (times.get(`${n} ${step}`) ?? 0) + 1;
    times.set(`${n} ${step}`, time);
    if (time < 3) onStep?.(replica); // else the last ones of a batch are hit each time they are tried, until they have no tries left
    return new Response(String(time));
  },
});
/** The replica in which the next step begins that has not been tried often; undefined when none does for a while. */
const nextStep = () => new Promise<string | undefined>((done) => {
  const end = (replica?: string) => { onStep = undefined; clearTimeout(timer); done(replica); };
  const timer = setTimeout(end, 5000);
  onStep = end;
});

// ---- Kild and its machine ----

const on = (script: string) => $`docker exec ${machine} sh -ec ${script}`.quiet().text();
const inspect = async (what: string) => (await $`docker inspect --format ${`{{range .NetworkSettings.Networks}}{{.${what}}}{{end}}`} ${machine}`.quiet().text()).trim();

class Refused extends Error {}
/** Asks until there is an answer, however often Kild is killed meanwhile. */
async function api<T = any>(method: string, path: string, body?: unknown): Promise<T> {
  for (const end = Date.now() + 120_000; ; await Bun.sleep(250)) {
    let why: unknown;
    try {
      const r = await fetch(url + path, { method, body: JSON.stringify(body), signal: AbortSignal.timeout(20_000),
        headers: { authorization: `Bearer ${KILD_TOKEN}`, "content-type": "application/json" } });
      const text = await r.text();
      if (r.ok) return (text ? JSON.parse(text) : undefined) as T;
      why = `${r.status} ${text}`;
      if (r.status < 500 && r.status !== 429) throw new Refused(`${method} ${path}: ${why}`);
    } catch (e) {
      if (e instanceof Refused) throw e;
      why ??= e;
    }
    if (Date.now() > end) throw new Error(`${method} ${path} got no answer for two minutes: ${why}`);
  }
}
async function until(what: string, ok: () => unknown, seconds = 180) {
  for (const end = Date.now() + seconds * 1000; !(await ok()); await Bun.sleep(250)) {
    if (Date.now() > end) throw new Error(`Not within ${seconds} s: ${what}`);
  }
  log(what);
}
const answers = () => fetch(`${url}/v1/health`, { signal: AbortSignal.timeout(2000) }).then((r) => r.ok, () => false);

/** Puts a version of the app into a folder, and says what its image is made of. */
const builds: Record<string, (dir: string, version: string) => Promise<string>> = {
  async ts(dir, version) {
    await $`bun build ${import.meta.dir}/app.ts --target bun --define ${`VERSION="${version}"`} --outfile ${dir}/app.js`.quiet();
    return 'FROM docker.io/oven/bun:1-alpine\nCOPY app.js /app.js\nCMD ["bun", "/app.js"]\n';
  },
  async python(dir, version) {
    await $`cp ${import.meta.dir}/app.py ${import.meta.dir}/../../sdk/workflows/python/kild_workflows/__init__.py ${dir}`;
    return `FROM docker.io/library/python:3.13-alpine\nCOPY __init__.py /kild_workflows.py\nCOPY app.py /app.py\nENV VERSION=${version}\nCMD ["python", "/app.py"]\n`;
  },
  async go(dir, version) {
    await $`go build -ldflags ${`-X main.version=${version}`} -o ${dir}/app .`.cwd(`${import.meta.dir}/go`).env({ ...process.env, CGO_ENABLED: "0" }).quiet();
    return 'FROM scratch\nCOPY app /app\nCMD ["/app"]\n';
  },
};
if (!builds[CRASH_APP]) throw new Error(`CRASH_APP is ${CRASH_APP}, and can be ${Object.keys(builds).join(", ")}`);

/** Puts a version of the app into Kild's registry, always under the same tag. */
async function push(version: string) {
  const dir = (await $`mktemp -d`.text()).trim(), name = `kild-two-nodes-crash:${version}`;
  await Bun.write(`${dir}/Dockerfile`, await builds[CRASH_APP]!(dir, version));
  await $`docker build --tag ${name} ${dir}`.quiet();
  await $`docker save ${name} | docker exec -i ${machine} ctr -n two-nodes images import -`.quiet();
  await $`docker image rm ${name}`.quiet();
  await $`rm -r ${dir}`;
  await on(`ctr -n two-nodes images tag --force docker.io/library/${name} ${IMAGE}
    ctr -n two-nodes images push --plain-http --platform "linux/$(dpkg --print-architecture)" ${IMAGE}`);
}

// ---- an app with workflows ----

const net = (await api<any[]>("GET", "/v1/components")).find((c) => c.component === "net/bridge");
await api("PUT", `/v1/components/${encodeURIComponent(net.id)}/config`, { config: { ...net.config, egressAllow: [`${await inspect("Gateway")}/32`] } });
for (const [key, value] of Object.entries({
  "deploy.hold.idle_timeout": 5000, "deploy.hold.check_interval": 5000, "deploy.hold.resume_window": 5000, "deploy.sleep.check_interval": 1000,
  "deploy.restart.backoff.max": 2000, "workflows.catch_up.spread": 3000,
})) await api("PUT", `/v1/config/instance/${key}`, { value });

const made = await api("POST", "/v1/projects", { name: "crash" });
const project: string = made.project.id, env: string = made.environment.id;
await push("one");
const change = (body: unknown) => api("POST", `/v1/environments/${env}/changeset/changes`, body);
const staged = await change({ op: "create", input: { name: "shop", kind: "service", source: { image: IMAGE }, config: { workflows: true, replicas: 2, restartPolicy: "always" } } });
const shop: string = staged.changes.findLast((c: any) => c.op === "create").resourceId;
await change({ op: "update", resourceId: shop, patch: { variables: { PORT: "3000", NOTES: `http://${await inspect("Gateway")}:${notebook.port}` } } });
await api("POST", `/v1/environments/${env}/changeset/apply`, { deploy: true, message: "version one" });
const deployment = async (id?: string) => (await api<any[]>("GET", `/v1/resources/${shop}/deployments`)).find((d) => !id || d.id === id);
await until("version one serves", async () => (await deployment()).state === "active");
const one: string = (await deployment()).id;
await until("Kild knows its workflows", async () => (await api("GET", `/v1/projects/${project}/workflows`)).workflows.length === 2);
await push("two"); // from now on the tag names the other code, and nobody has deployed it

// ---- what people do meanwhile ----

interface Run { id: string; key: string; status: string; now?: string; deploymentId?: string }
/** Where a run stands: with its failed tries and the time of the next one. */
const stands = (r: any) => `${r?.busy ? "runs" : r?.status}, ${r?.held ?? "nothing holds it"}, at ${JSON.stringify(r?.timeline?.at(-1))}`;
let runs: Run[] = [], over = false;
let pays = (n: number) => n < RUNS / 4;
const start = (from: number, to: number) => Promise.all(Array.from({ length: to - from }, (_, i) =>
  api("POST", `/v1/environments/${env}/workflows/runs`, { workflow: "order", data: { n: from + i }, key: String(from + i) })));
const done = (from: number, to: number) => () => runs.filter((r) => r.status === "done" && Number(r.key) >= from && Number(r.key) < to).length === to - from;
/** Measures how long the paid runs of version one stand still, and says why when that takes long. */
let entry = "";
async function watch() {
  const late = runs.filter((r) => r.status !== "done" && r.deploymentId === one && pays(Number(r.key)));
  if (!late.length) moved = Date.now();
  still = Math.max(still, Date.now() - moved);
  if (Date.now() - moved < 15_000) return;
  const [version, run] = await Promise.all([old(), api("GET", `/v1/projects/${project}/workflows/runs/${late[0]!.id}`)]);
  const line = `${late.length} paid runs stand still. Version one ${version?.state ?? "serves"}, order ${run.key} ${stands(run)}`;
  if (line !== entry) log((entry = line));
}
async function customers() {
  while (!over) {
    runs = (await api("GET", `/v1/projects/${project}/workflows/runs?workflow=order&limit=200`)).items;
    await Promise.all(runs.filter((r) => r.status === "waiting" && r.now === "paid" && pays(Number(r.key))).map((r) =>
      api("POST", `/v1/environments/${env}/workflows/events`, { name: "order.paid", match: r.key, data: { n: Number(r.key) } })));
    await watch();
    await Bun.sleep(400);
  }
}

// ---- what goes wrong meanwhile ----

const kills: { what: "Kild" | "app" | "power"; replica?: string; from: number; to: number }[] = [];
const killed = (what: string) => kills.filter((k) => k.what === what).length;
let turn: Promise<unknown> = Promise.resolve();
/** One thing at a time: nothing is killed while f runs. */
const alone = <T>(f: () => Promise<T>) => {
  const mine = turn.then(f);
  turn = mine.catch(() => {});
  return mine;
};
async function accidents() {
  while (!over) {
    await Bun.sleep(between(2000, 6000));
    const late = between(0, 300), more = Math.floor(random() * 3);
    await alone(async () => {
      const replica = await nextStep(); // in the middle of a step, when there is one
      await Bun.sleep(late);
      if (over) return;
      const from = Date.now();
      if (!replica || killed("app") >= 2 * killed("Kild") + more) { // the app about twice as often, and only Kild while no step runs
        await on("systemctl reset-failed kild; systemctl kill -s KILL kild"); // else systemd gives up after five
        await Bun.sleep(1000);
        await until("Kild was killed, and is back", answers);
        kills.push({ what: "Kild", from, to: Date.now() });
      } else if ((await $`docker exec ${machine} ctr -n kild tasks kill -s SIGKILL ${`k-${replica}`}`.quiet().nothrow()).exitCode === 0) {
        kills.push({ what: "app", replica, from, to: Date.now() });
        log(`the app was killed in ${replica}`);
      } else log("the app was not killed: it was gone already");
    });
  }
}
async function cutPower() {
  const from = Date.now();
  await $`docker kill ${machine}`.quiet();
  await $`docker start ${machine}`.quiet();
  url = `http://${await inspect("IPAddress")}:7680`;
  await until("the power was cut, and Kild is back", answers);
  kills.push({ what: "power", from, to: Date.now() });
}

// ---- the story ----

const old = async () => (await api("GET", `/v1/projects/${project}/workflows`)).versions.find((v: any) => v.deploymentId === one);
async function story() {
  await start(0, RUNS / 2);
  await until("the first quarter of the runs is done", done(0, RUNS / 4));
  const two: string = (await alone(() => api("POST", `/v1/resources/${shop}/redeploy`))).id;
  await start(RUNS / 2, RUNS);
  await until("version two serves", async () => (await deployment(two)).state === "active");
  pays = (n) => n < RUNS / 4 || n >= RUNS / 2;
  await until("version one is kept, asleep", async () => (await old())?.state === "asleep");
  for (let from = RUNS / 4; from < RUNS / 2; from += RUNS / 20) {
    const to = from + RUNS / 20;
    pays = (n) => n < to || n >= RUNS / 2;
    if (from === (RUNS * 7) / 20) await alone(cutPower);
    await until(`the runs up to ${to} are done in version one`, done(from, to));
    if (to < RUNS / 2) await until("version one sleeps again", async () => (await old())?.state === "asleep");
  }
  await until("all runs are done", done(0, RUNS), 300);
  over = true;
}

/** Why steps ran more than once. */
const again = { failed: 0, cut: 0, lost: 0 };
/** Whether what a try did last came to nothing because it was killed, or whoever it told. Two seconds are plenty for the longest step and for Kild to store what it was told. */
const inVain = (last: Note) => kills.some((k) => last.at > k.from - 2000 && last.at < k.to && (!k.replica || k.replica === last.replica));

function count(): string[] {
  const wrong: string[] = [], ofRun = Map.groupBy(notes, (x) => x.n);
  for (let n = 0; n < RUNS; n++) {
    const mine = runs.filter((r) => r.key === String(n)), said = ofRun.get(n) ?? [];
    if (mine.length !== 1) wrong.push(`order ${n} has ${mine.length} runs`);
    const version = mine[0]?.deploymentId === one ? "one" : "two";
    if (said.some((x) => x.version !== version)) wrong.push(`order ${n} belongs to version ${version} and ran in the other one`);
    if (said.some((x) => x.step === "paid" && x.what !== String(n))) wrong.push(`order ${n} got the event of another one`);
    for (const step of STEPS) {
      const of = said.filter((x) => x.step === step), first = of.findIndex((x) => x.kind === "given");
      const results = new Set(of.filter((x) => x.kind === "given").map((x) => x.what));
      if (results.size !== 1) wrong.push(`${step} of order ${n} has ${results.size} results: ${[...results]}`);
      else if (of.slice(first).some((x) => x.kind === "ran")) wrong.push(`${step} of order ${n} ran again after it had finished`);
      else if (of.slice(0, first).findLast((x) => x.kind === "ran")?.what !== of[first]!.what) wrong.push(`the result of ${step} of order ${n} is not the one of the last time it ran`);
      const tries = of.filter((x) => x.kind === "ran");
      for (const t of tries.slice(0, -1)) {
        const end = of.find((x) => x.kind === "ended" && x.what === t.what);
        if (end && t === tries[0] && step === "charge" && n % 10 === 0) again.failed++;
        else if (!inVain(end ?? t)) wrong.push(`${step} of order ${n} ran again although nobody was killed when it ${end ? "had ended" : "ran"}`);
        else again[end ? "lost" : "cut"]++;
      }
    }
  }
  return wrong;
}

try {
  await Promise.all([customers(), accidents(), story()]);
  runs = (await api("GET", `/v1/projects/${project}/workflows/runs?workflow=order&limit=200`)).items;
  const wrong = count(), ran = notes.filter((x) => x.kind === "ran").length, first = runs.filter((r) => r.deploymentId === one).length;
  log(`${runs.length} runs, ${first} of them in version one. ${RUNS * STEPS.length} steps ran ${ran} times: ${again.failed} had to fail once, ${again.cut} were cut off in the middle, and ${again.lost} had just ended when Kild or their replica was killed`);
  log(`Kild was killed ${killed("Kild")} times, the app ${killed("app")} times, and the power was cut ${killed("power")} time`);
  log(`MEASURED  paid runs of version one stood still for ${(still / 1000).toFixed(1)} s at most`);
  if (wrong.length) throw new Error(`${wrong.length} things are wrong:\n${wrong.slice(0, 40).join("\n")}`);
  if (still > 60_000) throw new Error("The runs of the old version waited too long, although they had been paid. The lines above say what for");
  if (first < RUNS / 2 || first === RUNS || killed("Kild") < 3 || killed("app") < 3) throw new Error("That was too little to prove anything. Give it another CRASH_SEED, or shorter pauses in accidents()");
  await until("version one is gone, as no run needs it", async () => (await deployment(one)).state === "removed", 60);
  const containers = (await on("ctr -n kild containers ls -q")).split("\n").filter((c) => c.includes(one));
  if (containers.length) throw new Error(`Containers of version one are left: ${containers}`);

  // ---- and what costs nothing ----

  const pid = (await on("systemctl show --property MainPID --value kild")).trim();
  const cpu = async () => Number(await on(`awk '{print $14 + $15}' /proc/${pid}/stat`)) / 100; // seconds
  const minute = async () => {
    const before = await cpu();
    await Bun.sleep(30_000);
    return 2 * ((await cpu()) - before);
  };
  const without = await minute();
  for (let i = 0; i < 1000; i += 50) await Promise.all(Array.from({ length: 50 }, () => api("POST", `/v1/environments/${env}/workflows/runs`, { workflow: "nap" })));
  await until("1000 runs sleep", async () => (await api("GET", `/v1/projects/${project}/workflows`)).workflows.find((w: any) => w.name === "nap").counts.waiting === 1000);
  await Bun.sleep(5000);
  const asleep = await minute();
  log(`MEASURED  Kild uses ${without.toFixed(2)} s of a processor per minute without them, and ${asleep.toFixed(2)} s with them`);
  if (asleep > without + 1) throw new Error("Runs that only sleep keep Kild busy");
  log("ok");
  process.exit(0);
} catch (e) {
  over = true;
  console.error(`\nFAIL  ${e instanceof Error ? e.message : e} ${(e as { stderr?: Buffer }).stderr ?? ""}`);
  const l = await api("GET", `/v1/projects/${project}/workflows`).catch(() => undefined);
  console.error("versions:", JSON.stringify(l?.versions), "\napps:", JSON.stringify(l?.apps));
  for (const r of runs.filter((x) => x.status !== "done" && pays(Number(x.key))).slice(0, 5)) {
    const d = await api("GET", `/v1/projects/${project}/workflows/runs/${r.id}`).catch(() => undefined);
    console.error(`order ${r.key} ${stands(d)}, reason: ${d?.reason}, error: ${JSON.stringify(d?.error)}`);
  }
  process.exit(1);
}
