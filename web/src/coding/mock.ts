// The in-browser coding backend (?mock=1), faithful to core/coding: the
// same states (queued → booting → cloning → working → idle | proposing →
// done), errors (what/why/fix) and live events on env.<id>. The agent is
// scripted like ai/fake's "health endpoint" scenario. An unattended task whose
// prompt mentions a workflow changes one, and waits for a person (held).
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { CodingApi, CodingTask, CodingTaskView, HeldFile, LoopEvent, NewTask } from "./api";
import { appendEvent } from "./logic";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;

let instance: CodingApi | null = null;
export function mockCoding(): CodingApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  const tasks = new Map<string, CodingTaskView>();
  const emit = (envId: string, kind: string, id: string, body: unknown) =>
    server.publish(`env.${envId}`, kind, id, body === null ? { case: undefined } : { case: "json", value: jsonBytes(body) }, false);
  const find = (id: string) => {
    const v = tasks.get(id);
    if (!v) throw new ApiError(404, "No such coding task", `${id} does not exist: it was deleted.`, "not_found");
    return v;
  };
  const save = (v: CodingTaskView, p: Partial<CodingTask>) => {
    Object.assign(v.task, p, { updatedAt: new Date().toISOString() });
    emit(v.task.environmentId, "coding.task.updated", v.task.id, v.task);
  };
  const event = (v: CodingTaskView, e: Omit<LoopEvent, "at">) => {
    const full = { ...e, at: new Date().toISOString() } as LoopEvent;
    v.events = appendEvent(v.events ?? [], full, Infinity); // the server keeps a text as one, too
    emit(v.task.environmentId, "coding.task.event", v.task.id, full);
  };
  const alive = (v: CodingTaskView) => tasks.get(v.task.id) === v && v.task.state !== "cancelled";

  async function agent(v: CodingTaskView, text: string) {
    save(v, { state: "working", message: "The agent is working." });
    const say = async (s: string) => {
      for (const w of s.split(/(?<= )/)) {
        if (!alive(v)) return;
        event(v, { type: "text", text: w });
        await sleep(40);
      }
    };
    await say(`Looking at the repository for: ${text.split("\n")[0]}\n\n`);
    event(v, { type: "tool_call", toolId: `t${v.events?.length}`, tool: "list_files", input: { path: "." } });
    await sleep(500);
    event(v, { type: "tool_result", toolId: `t${(v.events?.length ?? 1) - 1}`, tool: "list_files", result: "package.json\nserver.js\nREADME.md" });
    const id = `t${v.events?.length}`;
    event(v, { type: "tool_call", toolId: id, tool: "write_file", input: { path: "health.js", content: 'module.exports = (req, res) => res.end("ok");\n' } });
    await sleep(700);
    if (!alive(v)) return;
    event(v, { type: "tool_result", toolId: id, tool: "write_file", result: "Wrote health.js (46 bytes)." });
    save(v, { changed: [...new Set([...(v.task.changed ?? []), "health.js"])] });
    await say("I added **health.js**, which answers `ok`. Wire it to `/healthz` in server.js if you want it routed.");
    event(v, { type: "turn", stopReason: "end_turn", model: "fake-1", usage: { inputTokens: 1240, outputTokens: 96 } });
    if (!alive(v)) return;
    if (v.task.headless) return /workflow/i.test(text) ? hold(v) : propose(v);
    save(v, { state: "idle", message: "Waiting for your next message, or open the pull request." });
  }

  // The server holds only an automation's change; here any prompt can ask for one.
  function hold(v: CodingTaskView) {
    const file = (path: string, content: string, more?: Partial<HeldFile>): HeldFile => ({ path, content, size: new TextEncoder().encode(content).length, ...more });
    const files = [
      file(".github/workflows/health.yml", "on: [push]\njobs:\n  health:\n    runs-on: ubuntu-latest\n    steps:\n      - run: curl --fail https://example.com/healthz\n", { protected: true }),
      file("health.js", 'module.exports = (req, res) => res.end("ok");\n'),
      { path: "docs/health.png", size: 48_213, binary: true },
      { path: "old-health.js", size: 0, deleted: true },
    ];
    save(v, {
      state: "held",
      message: "It changed files that run in CI or configure Kild (coding.protected_paths), so a person opens this pull request: read the change, then open it or drop it.",
      changed: files.map((f) => f.path),
      hold: { reason: "protected", digest: crypto.randomUUID(), summary: "Added health.js, which answers `ok`, and a workflow that checks it on every push.", files },
    });
  }

  async function propose(v: CodingTaskView) {
    save(v, { state: "proposing", message: `Opening a pull request on ${v.task.repository}.` });
    await sleep(900);
    if (!alive(v)) return;
    const number = 1000 + Math.floor(Math.random() * 9000);
    save(v, {
      state: "done",
      hold: undefined,
      message: "The pull request is open; its preview environment deploys when the forge's webhook arrives.",
      pullRequest: { number, url: `https://github.com/${v.task.repository}/pull/${number}`, commit: Math.random().toString(16).slice(2, 14).padEnd(40, "0") },
      finishedAt: new Date().toISOString(),
    });
  }

  async function run(v: CodingTaskView) {
    await sleep(300);
    if (!alive(v)) return;
    save(v, { state: "booting", message: "Starting the sandbox." });
    await sleep(1400);
    if (!alive(v)) return;
    save(v, { state: "cloning", message: `Checking out ${v.task.repository}.` });
    await sleep(900);
    if (alive(v)) await agent(v, v.task.prompt);
  }

  return (instance = {
    list: async (envId) => [...tasks.values()].filter((v) => v.task.environmentId === envId).map((v) => clone(v.task)).reverse(),
    get: async (id) => clone(find(id)),
    create: async (envId, body: NewTask) => {
      const e = server.state.environments.find((x) => x.id === envId);
      if (!e) throw new ApiError(404, "Environment not found", `No environment ${envId}. It may have been deleted.`, "not_found");
      if (!body.prompt.trim()) throw new ApiError(400, "Say what to do", "The prompt is empty. Describe the change as you would to a colleague.", "invalid");
      if (!/^[\w.-]+\/[\w.-]+$/.test(body.repository)) throw new ApiError(400, "Which repository?", `"${body.repository}" is not owner/name, for example acme/web.`, "invalid");
      const now = new Date().toISOString();
      const id = `code_${Math.random().toString(36).slice(2, 12)}`;
      const title = body.title?.trim() || (body.prompt.trim().split("\n")[0] ?? "").slice(0, 72);
      const task: CodingTask = {
        id,
        environmentId: envId,
        projectId: e.projectId,
        repository: body.repository,
        source: body.source ?? "g/github",
        baseBranch: body.baseBranch ?? "",
        branch: `kild/${title.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "").slice(0, 40)}-${id.slice(-4)}`,
        headless: body.headless,
        prompt: body.prompt,
        title,
        state: "queued",
        message: "Waiting for a free slot.",
        createdAt: now,
        createdBy: "you",
        updatedAt: now,
      };
      const v: CodingTaskView = { task, events: [] };
      tasks.set(id, v);
      emit(envId, "coding.task.updated", id, task);
      void run(v);
      return clone(task);
    },
    cancel: async (id) => {
      const v = find(id);
      if (["done", "failed", "cancelled"].includes(v.task.state)) throw new ApiError(409, "It already ended", `The task is ${v.task.state}.`, "conflict");
      save(v, { state: "cancelled", hold: undefined, message: "Cancelled. Its sandbox is paused; delete the task to remove it.", finishedAt: new Date().toISOString() });
      return clone(v.task);
    },
    remove: async (id) => {
      const v = find(id);
      tasks.delete(id);
      emit(v.task.environmentId, "coding.task.deleted", id, null);
    },
    message: async (id, text) => {
      const v = find(id);
      if (v.task.state !== "idle") throw new ApiError(409, "It is busy", `The workspace is ${v.task.state}; send when it is idle.`, "conflict");
      event(v, { type: "user", text });
      void agent(v, text);
      return clone(v.task);
    },
    propose: async (id) => {
      const v = find(id);
      if (v.task.state !== "idle") throw new ApiError(409, "It is busy", `The workspace is ${v.task.state}; open the pull request when it is idle.`, "conflict");
      if (!v.task.changed?.length) throw new ApiError(400, "Nothing to propose", "The agent changed no files yet. Ask it for a change first.", "invalid");
      void propose(v);
      return clone({ ...v.task, state: "proposing" as const });
    },
    release: async (id, digest) => {
      const v = find(id);
      if (v.task.state !== "held" || !v.task.hold) throw new ApiError(409, "No change waits for you", `The task is ${v.task.state}.`, "conflict");
      if (digest !== v.task.hold.digest) throw new ApiError(409, "The change is not the one you read", "Load the task again, read its files and send their digest.", "conflict");
      void propose(v);
      return clone({ ...v.task, state: "proposing" as const });
    },
  });
}
