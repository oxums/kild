// The in-browser coding backend (?mock=1), faithful to core/coding: the
// same states (queued → booting → cloning → working → idle | proposing →
// done), errors (what/why/fix), messages that wait until the agent's next step
// and live events on env.<id>. The agent plays a script with fx's tools: it adds
// an endpoint, its test fails, and it repairs that. An unattended task whose prompt mentions a
// workflow changes one, and waits for a person (held); one that mentions an old
// image is done by Kild's own agent; a message with "no model" fails.
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { CodingApi, CodingTask, CodingTaskView, HeldFile, LoopEvent, NewTask, QueuedMessage } from "./api";
import { appendEvent, terminal } from "./logic";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const invalid = (detail: string) => new ApiError(422, "Not valid", `invalid: ${detail}`, "invalid");
const conflict = (detail: string) => new ApiError(409, "Conflict", `conflict: ${detail}`, "conflict");
const notFound = (detail: string) => new ApiError(404, "Not found", `not found: ${detail}`, "not_found");

/** What the agent does: it says something, or uses a tool for so many ms. */
type Act = { say: string } | { tool: string; input: Record<string, unknown>; ms: number; result: string; isError?: boolean };

const SERVER = `const http = require("node:http");
const home = require("./home");

const server = http.createServer((req, res) => {
  if (req.url === "/") return home(req, res);
  res.writeHead(404).end();
});

server.listen(process.env.PORT ?? 3000);
module.exports = server;
`;
const TEST = `const test = require("node:test");
const assert = require("node:assert");
const server = require("../server");

test("GET /healthz answers ok", async () => {
  const { port } = server.address();
  const res = await fetch(\`http://127.0.0.1:\${port}/healthz\`);
  assert.equal(await res.text(), "ok");
});
`;

function script(first: boolean, own: boolean, text: string): Act[] {
  const sh = (command: string, ms: number, result: string, isError?: boolean): Act => ({ tool: own ? "run" : "shell", input: own ? { command } : { action: "run", command }, ms, result, isError });
  const edit = (path: string, before: string, after: string): Act => ({ tool: "edit_file", input: own ? { path, old_text: before, new_text: after } : { path, old_string: before, new_string: after }, ms: 260, result: `edited ${path}` });
  if (!first)
    return [
      { say: "I look at what is there first.\n\n" },
      { tool: "read_file", input: { path: "health.js" }, ms: 300, result: 'module.exports = (req, res) => res.end("ok");\n' },
      edit("health.js", 'module.exports = (req, res) => res.end("ok");', 'module.exports = (req, res) => {\n  res.setHeader("cache-control", "no-store");\n  res.end("ok");\n};'),
      sh("npm test", 1500, "exit 0\n\u001b[32m✔\u001b[0m GET / answers\n\u001b[32m✔\u001b[0m GET /healthz answers ok\n\n2 passing (31ms)"),
      { say: `Done: **${text.split("\n")[0]!.slice(0, 60)}**. \`/healthz\` also says \`cache-control: no-store\` now, so no proxy keeps an old answer.` },
    ];
  return [
    { say: "I look at how the server is put together first.\n\n" },
    own ? { tool: "list_files", input: { path: "." }, ms: 400, result: "home.js\npackage.json\nserver.js\ntest/" } : { tool: "glob_files", input: { pattern: "**/*.js" }, ms: 400, result: "home.js\nserver.js\ntest/server.test.js" },
    { tool: "read_file", input: { path: "server.js" }, ms: 300, result: SERVER },
    { tool: "write_file", input: { path: "health.js", content: 'module.exports = (req, res) => res.end("ok");\n' }, ms: 260, result: "wrote health.js (46 bytes)" },
    edit("server.js", 'const home = require("./home");', 'const health = require("./health");\nconst home = require("./home");'),
    edit("server.js", '  if (req.url === "/") return home(req, res);', '  if (req.url === "/") return home(req, res);\n  if (req.url === "/healthz") return health(req, res);'),
    { tool: "write_file", input: { path: "test/health.test.js", content: TEST }, ms: 260, result: `wrote test/health.test.js (${TEST.length} bytes)` },
    sh("npm test", 1700, "exit 1\n\u001b[32m✔\u001b[0m GET / answers\n\u001b[31m✖\u001b[0m GET /healthz answers ok\n  TypeError: Cannot destructure property 'port' of 'server.address(...)' as it is null.\n\n1 passing, \u001b[31m1 failing\u001b[0m", true),
    { say: "The test asks before the server listens. It has to wait for that.\n\n" },
    edit("test/health.test.js", "  const { port } = server.address();", '  if (!server.listening) await once(server, "listening");\n  const { port } = server.address();'),
    edit("test/health.test.js", 'const assert = require("node:assert");', 'const assert = require("node:assert");\nconst { once } = require("node:events");'),
    sh("npm test", 1500, "exit 0\n\u001b[32m✔\u001b[0m GET / answers\n\u001b[32m✔\u001b[0m GET /healthz answers ok\n\n2 passing (38ms)"),
    { say: "`GET /healthz` answers `ok` now, and a test covers it.\n\n- **health.js** is the handler, routed in `server.js`\n- **test/health.test.js** waits until the server listens, then asks\n\nIt says nothing about the database. Should it?" },
  ];
}
const FILES = ["health.js", "server.js", "test/health.test.js"];
const turn = { type: "turn", stopReason: "end_turn", model: "fake-1", usage: { inputTokens: 1240, outputTokens: 96 } } as const;
const IDLE = "Waiting for your next message, or Open pull request.";

let instance: CodingApi | null = null;
export function mockCoding(): CodingApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  const tasks = new Map<string, CodingTaskView>();
  /** Who works now, by task; why: somebody ended that answer. */
  const runs = new Map<string, { why?: "stopped" | "next" }>();
  const emit = (envId: string, kind: string, id: string, body: unknown) =>
    server.publish(`env.${envId}`, kind, id, body === null ? { case: undefined } : { case: "json", value: jsonBytes(body) }, false);
  const find = (id: string) => {
    const v = tasks.get(id);
    if (!v) throw notFound(`no coding task ${id} (it may have been deleted)`);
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
  const line = (v: CodingTaskView, queue: QueuedMessage[]) => {
    v.queue = queue;
    emit(v.task.environmentId, "coding.task.queue", v.task.id, { queue });
  };
  const alive = (v: CodingTaskView) => tasks.get(v.task.id) === v && v.task.state !== "cancelled";

  /** The agent reads all that waits, in the order it was said. */
  const reads = (v: CodingTaskView) => {
    const said = v.queue;
    if (said.length) line(v, []);
    for (const m of said) event(v, { type: "user", text: m.text });
    return said.map((m) => m.text).join("\n");
  };

  async function agent(v: CodingTaskView, text: string) {
    const own = /old image/i.test(v.task.prompt);
    const run: { why?: "stopped" | "next" } = {};
    runs.set(v.task.id, run);
    const on = () => alive(v) && !run.why;
    const nap = async (ms: number) => {
      for (let i = 0; i < ms && on(); i += 50) await sleep(Math.min(50, ms - i));
    };
    if (Date.now() - Date.parse(v.task.updatedAt) > 20 * 60_000) { // it rested: its sandbox is paused
      save(v, { state: "working", message: "Waking the sandbox." });
      await nap(1200);
    }
    save(v, { state: "working", message: "The agent is working.", agent: own ? "kild" : "fx 0.0.21" });
    const first = !v.events?.some((e) => e.type === "tool_call");
    if (own && first) event(v, { type: "note", text: "Kild's own agent does this: the fx of this workspace image is 0.0.9, and Kild needs 0.0.20 or newer. Update it in the image (fx upgrade)" });
    text = reads(v) || text;
    await nap(700);
    const gone = /no model/i.test(text) && "model provider ai/anthropic: the key is not valid any more. Put a new one in Settings → AI";
    const acts = gone ? [] : script(first, own, text);
    for (let a; (a = acts.shift()); ) {
      if ("say" in a) {
        for (const w of a.say.split(/(?<= )/)) {
          if (!on()) break;
          event(v, { type: "text", text: w });
          await nap(35);
        }
        if (acts.length || !on()) continue;
        event(v, turn);
        save(v, { usage: { inputTokens: (v.task.usage?.inputTokens ?? 0) + turn.usage.inputTokens, outputTokens: (v.task.usage?.outputTokens ?? 0) + turn.usage.outputTokens } });
        const more = reads(v); // said during its last words: it goes on with that
        if (more) acts.push(...script(false, own, more));
        continue;
      }
      if (!on()) break;
      const toolId = `t${v.events?.length}`;
      event(v, { type: "tool_call", toolId, tool: a.tool, input: a.input });
      await nap(a.ms);
      if (!alive(v)) return;
      event(v, { type: "tool_result", toolId, tool: a.tool, ...(run.why ? { result: "No result: the task ended first.", isError: true } : { result: a.result, isError: a.isError }) });
      const path = a.input.path;
      if (!run.why && typeof path === "string" && FILES.includes(path) && a.tool !== "read_file") save(v, { changed: [...new Set([...(v.task.changed ?? []), path])].sort() });
      const more = on() && reads(v);
      if (more) acts.unshift({ say: `I take that along: **${more.split("\n")[0]!.slice(0, 60)}**.\n\n` });
      await nap(250);
    }
    if (!alive(v)) return;
    if (run.why || gone) event(v, gone ? { type: "error", text: gone } : { type: "note", text: "Stopped.", code: "stopped" });
    if (v.task.headless) return gone ? save(v, { state: "failed", message: gone, finishedAt: new Date().toISOString() }) : /workflow/i.test(text) ? hold(v) : propose(v);
    save(v, { state: "idle", message: gone || (run.why ? "Stopped." : IDLE) });
    if (run.why !== "stopped" && !gone) next(v);
  }

  function next(v: CodingTaskView) {
    const text = reads(v);
    if (text) void agent(v, text);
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

  async function start(v: CodingTaskView) {
    await sleep(300);
    if (!alive(v)) return;
    save(v, { state: "booting", message: "Starting the sandbox." });
    await sleep(1400);
    if (!alive(v)) return;
    save(v, { state: "cloning", message: `Checking out ${v.task.repository}.` });
    await sleep(900);
    if (alive(v)) await agent(v, v.task.prompt);
  }

  /** One conversation is there from the start, as somebody left it a while ago. */
  function seed() {
    const e = server!.state.environments.find((x) => x.id === "env_prod");
    if (!e) return;
    let at = Date.now() - 26 * 60_000;
    const created = new Date(at).toISOString();
    const events: LoopEvent[] = [];
    const put = (x: Omit<LoopEvent, "at">, ms: number) => events.push({ ...x, at: new Date((at += ms)).toISOString() } as LoopEvent);
    const play = (acts: Act[]) => {
      for (const [i, a] of acts.entries()) {
        if ("say" in a) put({ type: "text", text: a.say }, 1800);
        else {
          put({ type: "tool_call", toolId: `s${events.length}-${i}`, tool: a.tool, input: a.input }, 900);
          put({ type: "tool_result", toolId: `s${events.length - 1}-${i}`, tool: a.tool, result: a.result, isError: a.isError }, a.ms * 3);
        }
      }
      put(turn, 600);
    };
    const ask = "Tell proxies not to keep the answer";
    play(script(true, false, ""));
    put({ type: "user", text: ask }, 4 * 60_000);
    play(script(false, false, ask));
    const task: CodingTask = {
      id: "code_example",
      environmentId: e.id,
      projectId: e.projectId,
      repository: "acme/web",
      source: "g/github",
      baseBranch: "main",
      branch: "kild/add-a-healthz-endpoint-k3x9",
      headless: false,
      prompt: "Add a /healthz endpoint that answers ok, and a test for it.",
      title: "Add a /healthz endpoint",
      state: "idle",
      message: IDLE,
      agent: "fx 0.0.21",
      changed: FILES,
      usage: { inputTokens: 2480, outputTokens: 192 },
      createdAt: created,
      createdBy: "you",
      updatedAt: new Date(at).toISOString(),
    };
    tasks.set(task.id, { task, events, queue: [] });
  }
  seed();

  return (instance = {
    list: async (envId) => [...tasks.values()].filter((v) => v.task.environmentId === envId).map((v) => clone(v.task)).reverse(),
    get: async (id) => clone(find(id)),
    create: async (envId, body: NewTask) => {
      const e = server.state.environments.find((x) => x.id === envId);
      if (!e) throw notFound(`no environment ${envId} (it may have been deleted)`);
      if (!body.prompt.trim()) throw invalid("say what the task should do (prompt)");
      const repository = body.repository.trim().replace(/^(?:[a-z]+:\/\/[^/]+\/|[\w.-]+@[\w.-]+:)/i, "").replace(/\/?(?:\.git)?$/, "");
      if (!/^[\w.-]+(\/[\w.-]+)+$/.test(repository)) throw invalid(`"${body.repository}" is not a repository: give it as owner/name (acme/web), or paste its URL`);
      const now = new Date().toISOString();
      const id = `code_${Math.random().toString(36).slice(2, 12)}`;
      const title = body.title?.trim() || (body.prompt.trim().split("\n")[0] ?? "").slice(0, 72);
      const task: CodingTask = {
        id,
        environmentId: envId,
        projectId: e.projectId,
        repository,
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
      const v: CodingTaskView = { task, events: [], queue: [] };
      tasks.set(id, v);
      emit(envId, "coding.task.updated", id, task);
      void start(v);
      return clone(task);
    },
    cancel: async (id) => {
      const v = find(id);
      if (!terminal(v.task.state)) save(v, { state: "cancelled", hold: undefined, message: "Cancelled.", finishedAt: new Date().toISOString() });
      return clone(v.task);
    },
    remove: async (id) => {
      const v = find(id);
      tasks.delete(id);
      emit(v.task.environmentId, "coding.task.deleted", id, null);
    },
    message: async (id, text, now) => {
      const v = find(id);
      const { state } = v.task;
      text = text.trim();
      if (!text && !now) throw invalid("the message is empty");
      if (v.task.headless) throw invalid("a headless task takes no messages; start a workspace (headless false) to talk to the agent");
      if (state === "proposing") throw conflict("the workspace's pull request is being opened, and an open one ends the workspace. If it does not open, send the message again");
      if (terminal(state) || state === "held") throw conflict(`the workspace is ${state}, so it takes no more messages. Start a new task`);
      await sleep(120); // a network
      if (text) v.queue = [...v.queue, { id: `msg_${Math.random().toString(36).slice(2, 12)}`, text, at: new Date().toISOString() }];
      const run = runs.get(id);
      if (v.task.state === "idle") next(v);
      else {
        line(v, v.queue);
        if (now && v.queue.length && v.task.state === "working" && run) run.why = "next";
      }
      return clone(v.task);
    },
    drop: async (id, messageId) => {
      const v = find(id);
      if (!v.queue.some((m) => m.id === messageId)) throw notFound("that message does not wait any more: the agent has it already, or somebody removed it");
      line(v, v.queue.filter((m) => m.id !== messageId));
    },
    stop: async (id) => {
      const v = find(id);
      const run = runs.get(id);
      if (v.task.state !== "working" && v.task.state !== "idle") throw conflict(`the workspace is ${v.task.state}, and only an agent at work can be stopped. Cancel the task to end it`);
      if (v.task.state === "working" && run) {
        run.why = "stopped";
        save(v, { message: "Stopping." });
      }
      return clone(v.task);
    },
    propose: async (id) => {
      const v = find(id);
      if (v.task.state !== "idle") throw conflict(`the workspace is ${v.task.state}; open the pull request when it is idle`);
      if (!v.task.changed?.length) throw invalid("the agent changed no files, so there is nothing to open a pull request for");
      void propose(v);
      return clone({ ...v.task, state: "proposing" as const });
    },
    release: async (id, digest) => {
      const v = find(id);
      if (v.task.state !== "held" || !v.task.hold) throw conflict(`the task is ${v.task.state}, so no change waits for you`);
      if (digest !== v.task.hold.digest) throw conflict(`the change is not the one you read: load the task again, read its files and send their digest (${v.task.hold.digest})`);
      void propose(v);
      return clone({ ...v.task, state: "proposing" as const });
    },
  });
}
