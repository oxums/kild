// The in-browser runtime backend (?mock=1), faithful to core/api/ops_files.go:
// cron views with next firings, manual and scheduled runs that publish
// cron.run on env.<id> (once at start, once at the end, same id), Stop, and
// serverless Sleep now / Start on the serving deployment with the server's
// messages. Runs live in memory (a reload forgets them, like a fresh history).
//
// Wakes go through every step in turn (D373), one more with each wake of a service:
// quick, then its image was pruned and is pulled, then it waits for a machine, then it
// fails (a full disk) and stays asleep with the reason.
//
// Try the failure paths: a cron service whose start command contains "fail"
// exits 1; one with "slow" runs past a short cronTimeout and is timed out.
import { ApiError } from "@/api/api";
import type { Deployment, Resource } from "@/api/types";
import { jsonBytes } from "@/live/frames";
import { nextRuns, parseCron } from "@/forms/cron";
import { isPausedAsleep, PAUSED_ASLEEP } from "@/lib/wake";
import type { CronRun, CronView, RuntimeApi } from "@/panel/runtime/api";
import { getSetting } from "@/settings/store";
import { mockServer } from "./index";
import type { MockServer } from "./server";

const iso = (t: number) => new Date(t).toISOString();
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const latency = () => {
  const lo = getSetting("ui.mock.latency_min");
  return sleep(lo + Math.random() * Math.max(0, getSetting("ui.mock.latency_max") - lo));
};
const HISTORY = 50;
const DEFAULT_TIMEOUT_MS = 3_600_000;

const scheduleOf = (r: Resource | undefined) => (typeof r?.config?.cronSchedule === "string" ? r.config.cronSchedule.trim() : "");

const OUTPUT = [
  ["Connecting to postgres.internal:5432", "Found 1,284 rows to process", "Processed 1,284 rows in 2.1s", "Sent 3 digest emails", "Done."],
  ["Starting cleanup", "Removed 42 expired sessions", "Vacuumed sessions table", "Done."],
  ["Fetching exchange rates", "Updated 31 currencies", "Done."],
];

export function createMockRuntime(server: MockServer): RuntimeApi {
  const runs = new Map<string, CronRun[]>();
  const timers = new Map<string, ReturnType<typeof setTimeout>>(); // run id → finish timer
  const wakes = new Map<string, number>(); // resource id → wakes so far
  const armed = new Map<string, ReturnType<typeof setTimeout>>(); // resource id → next firing

  const head = (rid: string) => {
    const r = server.headResource(rid);
    if (!r) throw new ApiError(404, "Service not found", `No service with id ${rid}. It may have been deleted; reload the canvas.`, "not_found");
    return r;
  };
  const serving = (rid: string, state: Deployment["state"]) => server.state.deployments.find((d) => d.resourceId === rid && d.state === state);
  const timeoutOf = (r: Resource) => (typeof r.config?.cronTimeout === "number" && r.config.cronTimeout > 0 ? r.config.cronTimeout * 1000 : DEFAULT_TIMEOUT_MS);

  const publish = (run: CronRun) => server.publish(`env.${run.environmentId}`, "cron.run", run.id, { case: "json", value: jsonBytes(run) });

  const put = (run: CronRun) => {
    const list = runs.get(run.resourceId) ?? [];
    const i = list.findIndex((x) => x.id === run.id);
    if (i >= 0) list[i] = run;
    else list.unshift(run);
    runs.set(run.resourceId, list.slice(0, HISTORY));
    publish(run);
  };

  function finish(run: CronRun, status: CronRun["status"], o: Partial<CronRun> = {}) {
    clearTimeout(timers.get(run.id));
    timers.delete(run.id);
    const end = Date.now();
    const done: CronRun = { ...run, status, finishedAt: iso(end), durationMs: end - Date.parse(run.startedAt ?? run.scheduledAt), ...o };
    put(done);
    if (done.output?.length) server.pushLogs(run.resourceId, done.output.map((text) => ({ stream: "stdout", text, deploymentId: run.deploymentId })));
  }

  function start(rid: string, trigger: CronRun["trigger"], at = Date.now()): CronRun {
    const r = head(rid);
    const dep = serving(rid, "active");
    if (!scheduleOf(r) || !dep)
      throw new ApiError(409, "Nothing scheduled", !scheduleOf(r) ? "This service has no cron schedule. Set one in Settings › Schedule and deploy." : "It has no active deployment to run. Deploy it first.", "no_cron");
    const base = { id: server.newId("run"), environmentId: r.environmentId, resourceId: rid, deploymentId: dep.id, trigger, scheduledAt: iso(at) };
    const overlap = typeof r.config?.cronOverlap === "string" ? r.config.cronOverlap : "skip";
    const busy = (runs.get(rid) ?? []).filter((x) => x.status === "running");
    if (trigger === "schedule" && busy.length && overlap === "skip") {
      const skipped: CronRun = { ...base, status: "skipped", message: "Skipped: the previous run was still going (overlap: skip)" };
      put(skipped);
      return skipped;
    }
    if (trigger === "schedule" && overlap === "replace") for (const b of busy) finish(b, "failed", { exitCode: 143, message: "Replaced by the next scheduled run (overlap: replace)" });
    const run: CronRun = { ...base, startedAt: iso(Date.now()), status: "running" };
    put(run);
    server.pushLogs(rid, [{ stream: "system", text: `Cron run started (${trigger === "manual" ? "Run now" : "scheduled"})`, deploymentId: dep.id }]);
    const cmd = String(r.config?.startCommand ?? "");
    const fail = /fail/i.test(cmd) || Math.random() < getSetting("ui.mock.deploy_failure_rate") / 2;
    const slow = /slow/i.test(cmd);
    const timeout = timeoutOf(r);
    const ms = slow ? timeout : 1500 + Math.random() * 4500;
    const out = OUTPUT[Math.floor(Math.random() * OUTPUT.length)]!;
    timers.set(
      run.id,
      setTimeout(() => {
        const cur = runs.get(rid)?.find((x) => x.id === run.id);
        if (cur?.status !== "running") return;
        if (slow && ms >= timeout) finish(cur, "timed_out", { exitCode: 137, message: `Stopped after ${Math.round(timeout / 1000)}s: it ran longer than the timeout (Settings › Schedule › timeout)`, output: out.slice(0, 2) });
        else if (fail) finish(cur, "failed", { exitCode: 1, output: [...out.slice(0, 2), "Error: connect ECONNREFUSED 10.42.0.7:5432", "    at TCPConnectWrap.afterConnect [as oncomplete] (node:net:1607:16)"] });
        else finish(cur, "succeeded", { exitCode: 0, output: out });
      }, ms),
    );
    return run;
  }

  /** Fires the schedule while the mock runs (re-armed after each firing and on every view). */
  function arm(rid: string) {
    clearTimeout(armed.get(rid));
    const c = parseCron(scheduleOf(server.headResource(rid)));
    if ("error" in c) return;
    const next = nextRuns(c, new Date(), 1)[0];
    if (!next) return;
    armed.set(
      rid,
      setTimeout(
        () => {
          armed.delete(rid);
          if (!scheduleOf(server.headResource(rid))) return;
          try {
            start(rid, "schedule", next.getTime());
          } catch {
            // not deployed any more: nothing to run
          }
          arm(rid);
        },
        Math.min(next.getTime() - Date.now(), 2 ** 31 - 1),
      ),
    );
  }

  /** A believable past: the last few firings before now, one of them failed. */
  function seed(r: Resource, depId: string) {
    const c = parseCron(scheduleOf(r));
    if ("error" in c) return [];
    const now = Date.now();
    for (const w of [3_600_000, 86_400_000, 14 * 86_400_000, 60 * 86_400_000]) {
      const past = nextRuns(c, new Date(now - w), 500).filter((d) => d.getTime() < now - 60_000);
      if (!past.length) continue;
      return past
        .slice(-6)
        .reverse()
        .map((d, i): CronRun => {
          const took = 1800 + ((i * 977) % 4000);
          const failed = i === 2;
          return {
            id: server.newId("run"),
            environmentId: r.environmentId,
            resourceId: r.id,
            deploymentId: depId,
            trigger: "schedule",
            scheduledAt: iso(d.getTime()),
            startedAt: iso(d.getTime() + 400),
            finishedAt: iso(d.getTime() + 400 + took),
            durationMs: took,
            status: failed ? "failed" : "succeeded",
            exitCode: failed ? 1 : 0,
            output: failed ? ["Connecting to postgres.internal:5432", "Error: connect ECONNREFUSED 10.42.0.7:5432"] : OUTPUT[i % OUTPUT.length],
          };
        });
    }
    return [];
  }

  return {
    async cron(rid) {
      await latency();
      const r = head(rid);
      const schedule = scheduleOf(r);
      const dep = serving(rid, "active");
      if (!runs.has(rid) && dep) runs.set(rid, seed(r, dep.id));
      if (schedule && dep) arm(rid);
      const c = schedule ? parseCron(schedule) : null;
      const view: CronView = {
        schedule,
        overlap: (["skip", "allow", "replace"].includes(String(r.config?.cronOverlap)) ? r.config!.cronOverlap : "skip") as CronView["overlap"],
        timeoutMs: timeoutOf(r),
        deploymentId: dep?.id,
        nextRuns: c && !("error" in c) ? nextRuns(c, new Date(), 5).map((d) => iso(d.getTime()).replace(/\.\d{3}Z$/, "Z")) : [],
        runs: runs.get(rid) ?? [],
      };
      return clone(view);
    },
    async runCron(rid) {
      await latency();
      return clone(start(rid, "manual"));
    },
    async stopCronRun(rid, runId) {
      await latency();
      const run = runs.get(rid)?.find((x) => x.id === runId);
      if (!run) throw new ApiError(404, "Run not found", `No run ${runId} of this service. It may have scrolled out of the history.`, "not_found");
      if (run.status !== "running") throw new ApiError(409, "Not running", "This run has already ended.", "not_running");
      // SIGTERM, a short grace, then it's gone.
      setTimeout(() => {
        const cur = runs.get(rid)?.find((x) => x.id === runId);
        if (cur?.status === "running") finish(cur, "failed", { exitCode: 143, message: "Stopped by Ada Lovelace (SIGTERM)", output: ["Received SIGTERM, shutting down"] });
      }, 600);
    },
    async sleep(rid) {
      await latency();
      const r = head(rid);
      if (scheduleOf(r)) throw new ApiError(400, "Can't sleep a cron job", "A cron service has no process to put to sleep; it runs only on its schedule.", "invalid");
      const d = serving(rid, "active");
      if (!d) throw new ApiError(409, "Not running", "The service has no active deployment to put to sleep. Deploy it, or wait for the current deploy to finish.", "conflict");
      const paused = !!r.config?.pauseWhenSleeping;
      server.setDeployment(d, "sleeping", `${paused ? PAUSED_ASLEEP : "Sleeping"}: put to sleep by hand. The next request wakes it`);
      server.pushLogs(rid, [{ stream: "system", text: `Put to sleep by hand: routes moved to the activator, replicas ${paused ? "paused" : "stopped"}`, deploymentId: d.id }]);
      return clone(d);
    },
    async wake(rid) {
      const d = serving(rid, "sleeping");
      if (!d) throw new ApiError(409, "Not sleeping", "The service has no sleeping deployment to wake.", "conflict");
      const t0 = Date.now();
      const paused = isPausedAsleep(d.state, d.message); // it goes on where it was: no step of a start (D466)
      const nth = paused ? 0 : (wakes.get(rid) ?? 0);
      if (!paused) wakes.set(rid, nth + 1);
      const step = async (text: string, ms: number) => {
        if (d.state !== "sleeping") return;
        server.setDeployment(d, "sleeping", `Waking up: ${text}`);
        await sleep(ms);
      };
      server.pushLogs(rid, [{ stream: "system", text: "Waking up: traffic arrived while it slept", deploymentId: d.id }]);
      if (nth % 4 === 2) {
        server.pushLogs(rid, [{ stream: "system", text: "[kild:step]Waiting for a machine: every machine that can run it is full", deploymentId: d.id }]);
        await step("waiting for a machine that can run it", 3000);
      }
      if (nth % 4 === 1 || nth % 4 === 3) {
        server.setDeployment(d, "sleeping", "Waking up: pulling its image");
        const failed = await server.pullToWake(d, String(head(rid).source?.image || "ghcr.io/acme/web:main"), nth % 4 === 3);
        if (failed && d.state === "sleeping") {
          server.pushLogs(rid, [{ stream: "stderr", text: `Could not wake up: ${failed}`, deploymentId: d.id }]);
          server.setDeployment(d, "sleeping", `Could not wake up: ${failed}`);
          throw new ApiError(409, "Could not wake it", `${failed}. Open its deploy logs for the reason.`, "wake_failed");
        }
      }
      if (!paused) await step("starting", 450 + Math.random() * 500);
      await step("waiting for its health check", paused ? 30 : 450 + Math.random() * 500);
      if (d.state !== "sleeping") throw new ApiError(409, "Could not wake it", `Its deployment is ${d.state} now (replaced or removed); retry to reach the current one. Open its deploy logs for the reason.`, "wake_failed");
      const took = paused ? `${Date.now() - t0}ms` : `${((Date.now() - t0) / 1000).toFixed(1)}s`;
      server.setDeployment(d, "active", `Running (woke up in ${took})`);
      server.pushLogs(rid, [{ stream: "system", text: `Awake in ${took}: serving the requests that waited`, deploymentId: d.id }]);
      return clone(d);
    },
    async pause(rid) {
      await latency();
      const r = head(rid);
      if (r.kind !== "service" && r.kind !== "function") throw new ApiError(400, "Can't pause this", `Only services and functions can be paused; ${r.name} is a ${r.kind}.`, "invalid");
      const d = serving(rid, "active") ?? serving(rid, "sleeping");
      if (!d) throw new ApiError(409, "Nothing is running", "The service has no running deployment to pause. Deploy it, or wait for the current deploy to finish.", "conflict");
      server.setDeployment(d, "paused", `Paused by ${server.state.user.name}`);
      server.pushLogs(rid, [{ stream: "system", text: "Paused by hand: replicas stopped; requests get the “Paused” page until Resume", deploymentId: d.id }]);
      return clone(d);
    },
    async resume(rid) {
      const d = serving(rid, "paused");
      if (!d) throw new ApiError(409, "Not paused", "The service isn't paused, so there is nothing to resume.", "conflict");
      const t0 = Date.now();
      server.setDeployment(d, "paused", "Resuming: starting its replicas");
      await sleep(900 + Math.random() * 1200);
      if (d.state !== "paused") throw new ApiError(409, "Could not resume it", `Its deployment is ${d.state} now (replaced or removed); retry to reach the current one. Open its deploy logs for the reason.`, "resume_failed");
      const took = ((Date.now() - t0) / 1000).toFixed(1);
      server.setDeployment(d, "active", `Running (resumed in ${took}s)`);
      server.pushLogs(rid, [{ stream: "system", text: `Resumed in ${took}s: serving again`, deploymentId: d.id }]);
      return clone(d);
    },
  };
}

let instance: RuntimeApi | null = null;
/** The runtime backend over the running MockServer. */
export function mockRuntime(): RuntimeApi {
  const server = mockServer();
  if (!server) throw new Error("mock server not started");
  return (instance ??= createMockRuntime(server));
}
