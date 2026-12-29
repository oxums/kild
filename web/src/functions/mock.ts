// The in-browser functions backend (?mock=1), shaped like core/api/ops_functions.go
// and ops_queue.go: three runners (f/deno, an isolate; f/wasm, an isolate that
// takes one compiled component; f/source, a process runner with presets),
// save-and-deploy (building, then active ~1.5 s later, with deployment.updated
// on env.<id>), check-as-you-type, test invokes and queues.
// Function sources (D121): a git or build source "fetches" the code when the
// deploy finishes (FunctionView.code with its origin). Failures to try:
// a path containing "missing" (not in the repository), a build path containing
// "huge" (too large), a file containing "syntax error" (check fails), a
// git/build source on f/source (source_needs_isolate), and for f/wasm a
// registry reference containing "missing" (not found), uploading anything that
// is not a component, and a component whose name contains "cut" (cut off once).
// Dev hook: window.__kildFunctions.state (runners, functions) — e.g.
// state.runners[0].available = false.
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { SocketLike } from "@/shell-tab/protocol";
import type { UploadOptions } from "@/buckets/api";
import type { FnArtifact, FunctionsApi } from "./api";
import { fileProblem } from "./artifact";
import { originLabel, presets } from "./logic";
import { mockCompile, wasmStarter } from "./mock-compile";
import { mockConnections } from "./mock-connections";
import type {
  DeploymentView,
  FunctionCheck,
  FunctionCode,
  FunctionInput,
  FunctionRunnerView,
  FunctionSave,
  FunctionTest,
  FunctionView,
  Invocation,
  QueueMessageView,
  Spec,
} from "@/gen/api/types.gen";

declare global {
  interface Window {
    __kildFunctions?: { state: State };
  }
}

/** How long a mock deploy takes (fetching or bundling, then active). */
const DEPLOY_MS = 1500;
/** How long a mock upload takes, and in how many steps its progress moves. */
const UPLOAD_MS = 1200;
const UPLOAD_STEPS = 12;

type LogLine = { function_id: string; level: string; seq: number; text: string; time_ms: number };
interface Fn {
  view: FunctionView;
  invocations: Invocation[];
  /** When the latest deployment finishes, and how (a failure message, or the fetched code). */
  pending?: { at: number; fail?: string; code?: FunctionCode };
}
interface State {
  runners: FunctionRunnerView[];
  fns: Map<string, Fn>;
  queues: Map<string, QueueMessageView[]>;
  logs: LogLine[];
  /** The uploaded components, by manifest digest. */
  components: Map<string, Blob>;
}

const clone = <T>(v: T): T => structuredClone(v);
const rnd = (n: number) => Array.from({ length: n }, () => Math.floor(Math.random() * 16).toString(16)).join("");
const now = () => new Date().toISOString();
const base = (p: string) => p.split("/").filter(Boolean).pop() ?? "";
const isFile = (p: string) => /\.[a-z0-9]+$/i.test(base(p));

const STARTER_TS = `// Answers every request with JSON. Edit and deploy (⌘S).
export default {
  async fetch(req: Request): Promise<Response> {
    const url = new URL(req.url);
    return Response.json({ hello: "world", path: url.pathname });
  },
};
`;
const STARTER_JS = STARTER_TS.replace("(req: Request): Promise<Response>", "(req)");
const STARTER_PY = `# Answers every request with JSON. Edit and deploy (Ctrl+S).
def handler(request):
    return {"hello": "world", "path": request.path}
`;

function seedRunners(): FunctionRunnerView[] {
  return [
    { id: "cmp_deno", component: "f/deno", name: "Deno", tier: "isolate", isolation: "V8 isolate", isDefault: true, available: true, enabled: true, permissions: true, artifacts: false, streams: false, languages: ["typescript", "javascript"], runtimes: ["deno 2.1"], maxTimeoutMs: 30_000 },
    { id: "cmp_wasm", component: "f/wasm", name: "WebAssembly", tier: "isolate", isolation: "Wasm sandbox", isDefault: false, available: true, enabled: true, permissions: true, artifacts: true, streams: true, fuel: true, reuse: true, interfaces: ["wasi-http@0.2", "kild-function@0.1"], presets: ["rust", "go", "javascript", "python"], maxArtifactBytes: 64 << 20, languages: ["wasm"], runtimes: ["f-wasm 0.1"], maxTimeoutMs: 1_800_000 },
    { id: "cmp_fsource", component: "f/source", name: "Node builds", tier: "process", isolation: "container", isDefault: false, available: true, enabled: true, permissions: false, artifacts: false, streams: false, presets: Object.keys(presets), languages: ["javascript", "typescript", "python", "go", "rust", "php", "ruby", "java", "csharp"], maxTimeoutMs: 300_000 },
  ];
}

function starter(preset?: string): Pick<Spec, "entry" | "files"> {
  if (preset === "python") return { entry: "main.py", files: [{ path: "main.py", content: STARTER_PY }, readme] };
  const other = preset ? STARTERS[preset] : undefined;
  if (other) return { entry: other[0], files: [{ path: other[0], content: other[1] }, readme] };
  if (preset === "node") return { entry: "index.js", files: [{ path: "index.js", content: STARTER_JS }, readme] };
  return { entry: "index.ts", files: [{ path: "index.ts", content: STARTER_TS }, readme, { path: ".kild/kild.d.ts", content: STARTER_TYPES }] };
}
/** Entry and content of the starters in plugins/function/source/presets, HTTP only. */
const STARTERS: Record<string, [string, string]> = {
  go: ["function.go", `package function

import (
	"encoding/json"
	"net/http"
)

func Handle(w http.ResponseWriter, r *http.Request) {
	json.NewEncoder(w).Encode(map[string]string{"hello": "world", "path": r.URL.Path})
}
`],
  rust: ["src/lib.rs", `use bytes::Bytes;
use http::{Request, Response};

pub async fn handle(req: Request<Bytes>) -> Response<String> {
    Response::new(format!("Hello from {}", req.uri().path()))
}
`],
  php: ["index.php", `<?php
header("content-type: application/json");
echo json_encode(["hello" => "world", "path" => $_SERVER["REQUEST_URI"]]);
`],
  ruby: ["function.rb", `HANDLE = ->(env) { [200, { "content-type" => "text/plain" }, ["Hello from #{env["PATH_INFO"]}"]] }
`],
  java: ["Function.java", `import com.sun.net.httpserver.HttpExchange;

public class Function {
  public void handle(HttpExchange exchange) throws java.io.IOException {
    byte[] body = "Hello, world!".getBytes();
    exchange.sendResponseHeaders(200, body.length);
    exchange.getResponseBody().write(body);
  }
}
`],
  dotnet: ["Function.cs", `using Microsoft.AspNetCore.Http;

public class Function
{
    public Task Handle(HttpContext context) => context.Response.WriteAsJsonAsync(new { hello = "world" });
}
`],
};
// Short stand-ins for the server's core/functions/starter README.md and kild.d.ts.
const readme = { path: "README.md", content: "# My function\n\nEdit the entry file, then Deploy. Logs are in the Logs tab, traces in Traces.\n" };
const STARTER_TYPES = "declare const kild: { log: Record<\"info\" | \"warn\" | \"error\", (msg: string, attrs?: Record<string, unknown>) => void>; traceId: string | undefined };\n";

/** The first bytes of a component: what a mock download holds. */
const COMPONENT_HEAD = new Uint8Array([0x00, 0x61, 0x73, 0x6d, 0x0d, 0x00, 0x01, 0x00]);
const fakeArtifact = (name: string, size: number): FnArtifact => ({ digest: `sha256:${rnd(64)}`, manifest: `sha256:${rnd(64)}`, size, name });

/** The fetched files of a git or build source (fake but plausible). */
function fetchedFiles(s: NonNullable<Spec["source"]>): { entry: string; files: NonNullable<Spec["files"]> } {
  const p = (s.path ?? "").replace(/^\/+|\/+$/g, "");
  if (p && isFile(p)) {
    const name = base(p);
    return { entry: name, files: [{ path: name, content: s.kind === "build" ? STARTER_JS.replace("// Answers", "// Built output. Answers") : STARTER_TS }] };
  }
  if (s.kind === "build")
    return {
      entry: s.entry || "worker.js",
      files: [
        { path: "worker.js", content: `import { greet } from "./chunks/util.js";\nexport default { fetch: (req) => Response.json(greet(new URL(req.url).pathname)) };\n` },
        { path: "chunks/util.js", content: `export const greet = (path) => ({ hello: "world", path });\n` },
        // Binary files are kept (D121): an empty WebAssembly module (magic and version).
        { path: "chunks/add.wasm", content: "AGFzbQEAAAA=", encoding: "base64" },
      ],
    };
  return {
    entry: s.entry || "worker.ts",
    files: [
      { path: "worker.ts", content: `import { greet } from "./lib/util.ts";\n\nexport default {\n  fetch: (req: Request) => Response.json(greet(new URL(req.url).pathname)),\n};\n` },
      { path: "lib/util.ts", content: `export const greet = (path: string) => ({ hello: "world", path });\n` },
    ],
  };
}

const fetchedSource = (spec: Spec) => (spec.source?.kind === "git" || spec.source?.kind === "build" || spec.source?.kind === "oci" ? spec.source : undefined);

/** What the deploy of spec ends in: a failure message (what, why, fix) or the fetched code. component: the runner takes one. */
function outcome(fnId: string, deploymentId: string, revision: number, spec: Spec, component: boolean): { fail?: string; code?: FunctionCode } {
  const s = fetchedSource(spec);
  if (!s) return {};
  if (s.kind === "oci") {
    const ref = s.ref ?? "";
    const name = ref.replace(/@.*$/, "").replace(/:[^/:]*$/, "");
    if (/missing/i.test(ref))
      return { fail: `pulling ${ref}: ${name.split("/")[0]} has no ${name.split("/").slice(1).join("/")} with that tag, or it is private: check the name and the tag, or add a login in Settings → Registries. Then redeploy.` };
    return {
      code: {
        deploymentId,
        revision,
        entry: "",
        files: [],
        artifact: fakeArtifact(`${base(name)}.wasm`, 1_430_000),
        origin: { kind: "oci", ref, image: ref.includes("@") ? ref : `${name}@sha256:${rnd(64)}`, fetchedAt: now() },
      },
    };
  }
  const path = (s.path ?? "").replace(/^\/+|\/+$/g, "");
  const at = `${s.repo}@${s.branch || "main"}`;
  if (s.kind === "git" && /missing/i.test(path))
    return {
      fail: `${path} is not in ${at}: the fetch found no such file or folder. Kild copies ${path} of ${at} with a one-line build: check the path exists on that branch (it is relative to the repository root) and that Kild can reach the repository (a private one needs Settings → Components → g/github). Fix it in the function's Settings → Source, then redeploy.`,
    };
  if (s.kind === "build" && /huge/i.test(path))
    return {
      fail: `${path} of the build of ${at} is too large to be a function's code: 12,480 files (functions.source.max_files is 200). Point the source at the folder the function needs (its built output, not the whole project), or raise functions.files.max_bytes / functions.source.max_files.`,
    };
  const commit = rnd(40);
  const { entry, files } = component ? { entry: "", files: [] } : fetchedFiles(s);
  return {
    code: {
      deploymentId,
      revision,
      entry,
      files,
      artifact: component ? fakeArtifact(isFile(path) ? base(path) : s.entry || "app.wasm", 2_250_000) : undefined,
      origin: { kind: s.kind as "git" | "build", repo: s.repo ?? "", branch: s.branch || "main", commit, path, image: s.kind === "build" ? `registry.kild.internal/fn-${fnId}:${commit.slice(0, 12)}` : undefined, fetchedAt: now() },
    },
  };
}

/** Source and file problems the check reports (the server's checkSource and the bundler). */
function problems(spec: Spec): string[] {
  const out: string[] = [];
  const s = fetchedSource(spec);
  if (s?.kind === "oci") return s.ref?.trim() ? out : ["source: name the component to pull, like ghcr.io/owner/name:1.0 (without spaces)"];
  if (s && !s.repo?.trim()) out.push("source: pick the repository the code comes from (github.com/owner/name)");
  if (s?.kind === "build" && !s.path?.trim()) out.push("source: name the file or folder of the build's result that is the function, e.g. dist/worker.js or dist");
  if (!s && spec.entry && !(spec.files ?? []).some((f) => f.path === spec.entry)) out.push(`The entry ${spec.entry} is not one of the files: add it, or pick another entry in Settings.`);
  const entry = (spec.files ?? []).find((f) => f.path === spec.entry);
  if (!s && entry?.encoding === "base64") out.push(`The entry file ${entry.path} is binary: the entry is a .ts or .js file that exports the handlers. Import ${entry.path} from it, and pick that file as the entry.`);
  for (const f of s ? [] : (spec.files ?? []).filter((x) => x.encoding !== "base64")) {
    const lines = f.content.split("\n");
    const i = lines.findIndex((l) => /syntax error/i.test(l));
    if (i >= 0) out.push(`${f.path}:${i + 1}:${lines[i]!.search(/syntax error/i) + 1}: Unexpected token: this line doesn't parse. Fix it; the check runs again as you type.`);
  }
  return out;
}

export function mockFunctions(): FunctionsApi {
  const st: State = { runners: seedRunners(), fns: new Map(), queues: new Map(), logs: [], components: new Map() };
  const server = mockServer();
  if (typeof window !== "undefined")
    // oxlint-disable-next-line no-underscore-dangle -- the documented dev hook name, like window.__kildMock
    window.__kildFunctions = { state: st };

  const emit = (envId: string, kind: string, id: string, body: unknown) => server?.publish(`env.${envId}`, kind, id, { case: "json", value: jsonBytes(body) }, false);
  const log = (fnId: string, text: string, level = "info") => {
    st.logs.push({ function_id: fnId, level, seq: st.logs.length + 1, text, time_ms: Date.now() });
    if (st.logs.length > 1000) st.logs.splice(0, st.logs.length - 1000);
  };
  const runnerOf = (id?: string) => {
    const r = id ? st.runners.find((x) => x.id === id) : st.runners.find((x) => x.isDefault);
    if (!r) throw new ApiError(422, "No such runner", `${id ?? "No default runner"} is not a function runner here. Pick one of: ${st.runners.map((x) => x.id).join(", ")} (Settings → Components).`, "invalid");
    return r;
  };
  const envOf = (rid: string) => {
    const r = server?.headResource(rid);
    const envId = r?.environmentId ?? "env_prod";
    const projectId = server?.state.environments.find((e) => e.id === envId)?.projectId ?? "prj_example";
    return { envId, projectId, name: r?.name ?? rid };
  };
  const view = (id: string, name: string, envId: string, projectId: string, runner: string, spec: Spec): FunctionView => ({
    id,
    name,
    environmentId: envId,
    projectId,
    revision: 0,
    runner,
    spec,
    schedules: [],
    bindings: { function: runner },
    publicPath: `/fn/${id}/`,
    invokePath: `/v1/functions/${id}/invoke/`,
  });
  const deployment = (f: FunctionView, state: string, p: Partial<DeploymentView> = {}): DeploymentView => ({
    id: `dep_${rnd(10)}`,
    attempt: 1,
    createdAt: now(),
    updatedAt: now(),
    environmentId: f.environmentId,
    resourceId: f.id,
    revision: f.revision,
    state,
    title: `Revision ${f.revision}`,
    triggeredByName: "Ada",
    ...p,
  });

  /** Finishes the latest deployment once its time has come (get and the timer both call it). */
  const settle = (fn: Fn) => {
    const p = fn.pending;
    if (!p || Date.now() < p.at) return;
    fn.pending = undefined;
    const f = fn.view;
    const d = f.latest!;
    Object.assign(d, { updatedAt: now(), finishedAt: now(), step: undefined });
    if (p.fail) {
      Object.assign(d, { state: "failed", message: p.fail });
      log(f.id, `Revision ${d.revision} failed: ${p.fail}`, "error");
    } else {
      Object.assign(d, { state: "active", message: undefined });
      if (f.serving && f.serving.id !== d.id) Object.assign(f.serving, { state: "removed", updatedAt: now() });
      f.serving = d;
      f.deployedFromRevision = d.revision;
      // The starter answers HTTP only; any other component here has the typed exports too.
      f.exports = !runnerOf(f.runner).artifacts ? undefined : f.spec.artifact?.name === "starter.wasm" ? ["http"] : ["http", "schedule", "queue"];
      if (p.code) {
        f.code = p.code;
        f.spec = { ...f.spec, origin: p.code.origin };
      }
      log(f.id, `Revision ${d.revision} is serving${p.code ? ` (${originLabel(p.code.origin)})` : ""}.`);
    }
    emit(f.environmentId, "deployment.updated", d.id, d);
  };

  const deploy = (fn: Fn) => {
    const f = fn.view;
    const src = fetchedSource(f.spec);
    const component = runnerOf(f.runner).artifacts;
    const message = src?.kind === "oci" ? `Pulling ${src.ref}` : src ? `Fetching ${src.path || "the root"} of ${src.repo}@${src.branch || "main"}` : component ? "Compiling the component" : "Bundling the code";
    const d = deployment(f, "building", { step: src ? "fetching" : "bundling", buildStartedAt: now(), repoUrl: src?.repo, message });
    f.latest = d;
    fn.pending = { at: Date.now() + DEPLOY_MS, ...outcome(f.id, d.id, f.revision, f.spec, component) };
    if (fn.pending.code) d.commitSha = fn.pending.code.origin.commit;
    log(f.id, `Deploying revision ${f.revision}…`);
    emit(f.environmentId, "deployment.created", d.id, d);
    setTimeout(() => settle(fn), DEPLOY_MS);
    return d;
  };

  const find = (id: string): Fn => {
    let fn = st.fns.get(id);
    if (!fn) {
      // Any function resource opens: one made before this page load gets the starter, deployed.
      const { envId, projectId, name } = envOf(id);
      const runner = runnerOf().id;
      const f = view(id, name, envId, projectId, runner, { ...starter(), http: { public: false }, limits: {}, permissions: {} });
      f.revision = 1;
      f.latest = f.serving = deployment(f, "active", { finishedAt: now() });
      f.deployedFromRevision = 1;
      fn = { view: f, invocations: [] };
      st.fns.set(id, fn);
    }
    settle(fn);
    return fn;
  };

  /** check's result, or the problem save and check both refuse with. */
  const checkSpec = (fn: Fn, body: FunctionSave): FunctionCheck => {
    const r = runnerOf(body.runner ?? fn.view.runner);
    const s = fetchedSource(body.spec);
    if (s && r.tier !== "isolate")
      throw new ApiError(
        422,
        "This runner cannot fetch code",
        `${r.component} builds a container from the function's own files, so its code cannot come from a repository, a build or a registry. Pick an isolate runner (f/deno, f/workerd, f/wasm) for this function, set the source back to Manual, or deploy the repository as a service instead.`,
        "source_needs_isolate",
      );
    // The same refusals as core/functions/artifact.go checkRunner.
    const no = (detail: string) => new ApiError(422, "The runner can't take this code", detail, "invalid");
    const { files, artifact, source, preset } = body.spec;
    const compiled = !!files?.length && !artifact && !s && !!preset && !!r.presets?.includes(preset); // Kild compiles them (D363)
    if (r.artifacts && files?.length && !compiled) throw no("this runner runs a compiled WebAssembly component, not source files: upload the .wasm file (PUT /v1/functions/{id}/artifact), or pick f/deno, f/workerd or f/source for these files");
    if (r.artifacts && !artifact && !s && !compiled) throw no("the function has no code yet: upload its .wasm component (PUT /v1/functions/{id}/artifact), or set its source to an OCI reference or a repository");
    if (!r.artifacts && artifact && !s) throw no("this runner runs source files, not a WebAssembly component: pick f/wasm for this function, or replace the component with files");
    if (!r.artifacts && source?.kind === "oci") throw no("an OCI reference is a source of WebAssembly components, which this runner does not run: pick f/wasm, or set the source to manual, git or build");
    const warnings = r.available ? [] : [`The runner cannot run functions now: ${r.unavailableReason ?? "it is not running"}`];
    return { errors: problems(body.spec), warnings, tier: r.tier || undefined };
  };

  const keep = (name: string, body: Blob) => {
    const a = fakeArtifact(name, body.size);
    st.components.set(a.manifest, body);
    return a;
  };

  /** The functions whose "cut" upload already failed once. */
  const cut = new Set<string>();
  /** One upload with its progress; the checks are the server's. */
  const receive = async (id: string, file: File, o: UploadOptions & { runner?: string } = {}): Promise<FnArtifact> => {
    const { view: f } = find(id);
    const r = runnerOf(o.runner ?? f.runner);
    if (!r.artifacts) throw new ApiError(409, "This runner takes source files", `${f.name} cannot run on ${r.id} as a compiled component: that runner takes source files. Pick f/wasm for it in its Code tab (or name it with runner=), or save its files with PUT /v1/functions/{id}.`, "runner_takes_files");
    for (let i = 1; i <= UPLOAD_STEPS; i++) {
      await new Promise((ok) => setTimeout(ok, UPLOAD_MS / UPLOAD_STEPS));
      if (o.signal?.aborted) throw new DOMException("Upload cancelled", "AbortError");
      if (i === UPLOAD_STEPS / 2 && file.name.includes("cut") && !cut.has(id)) {
        cut.add(id);
        throw new ApiError(0, "Can't reach the server", "The upload was cut off. Check your connection, then retry.", "network");
      }
      o.onProgress?.(Math.round((file.size * i) / UPLOAD_STEPS), file.size);
    }
    const bad = await fileProblem(file, r.maxArtifactBytes);
    if (bad) throw new ApiError(422, "Not a WebAssembly component", bad, "invalid");
    return keep(file.name, file);
  };

  const queueKey = (envId: string, name: string) => `${envId}/${name}`;
  const queueOf = (envId: string, name: string) => {
    const k = queueKey(envId, name);
    let q = st.queues.get(k);
    if (!q) st.queues.set(k, (q = []));
    return q;
  };

  const save = (id: string, body: FunctionSave) => {
    const fn = find(id);
    const f = fn.view;
    if (body.baseRevision && body.baseRevision !== f.revision)
      throw new ApiError(409, "Someone else saved this function", `You edited revision ${body.baseRevision}, but it is at revision ${f.revision} now. Reload theirs, or save again with baseRevision 0 to overwrite it.`, "function_changed");
    const chk = checkSpec(fn, body);
    if (chk.errors?.length) throw new ApiError(422, "The function has errors", `${chk.errors[0]} Fix it, then deploy again.`, "invalid");
    // origin is the server's (readonly): what the client sends is ignored, a deploy fetches again.
    const { origin: _ignored, ...spec } = clone(body.spec);
    if (fetchedSource(spec)) delete spec.artifact; // each deployment gets its own
    if (body.runner) f.runner = body.runner;
    f.spec = spec;
    f.revision++;
    f.schedules = (spec.schedules ?? []).map((s) => ({ ...s }));
    if (!fetchedSource(spec)) f.code = undefined;
    const d = body.deploy ? deploy(fn) : undefined;
    return clone({ function: f, revision: f.revision, deployment: d, warnings: chk.warnings });
  };

  return {
    ...mockCompile(
      (id) => find(id).view,
      (language, row) => server?.publish("instance", "function.toolchain", language, { case: "json", value: jsonBytes(row) }, false),
    ),
    runners: async () => clone(st.runners),
    create: async (envId: string, body: FunctionInput) => {
      const name = body.name.trim();
      if (!name) throw new ApiError(422, "Name the function", "A function needs a name, e.g. resize-images.", "invalid");
      const runner = runnerOf(body.runner);
      if (!runner.available) throw new ApiError(409, `${runner.name} isn't running`, `${runner.unavailableReason ?? "The runner is unavailable."} Start it in Settings → Components, or pick another runner.`, "runner_unavailable");
      const id = server?.newId("res") ?? `res_${rnd(8)}`;
      const projectId = server?.state.environments.find((e) => e.id === envId)?.projectId ?? "prj_example";
      const code = runner.artifacts && body.preset ? wasmStarter(body.preset, name) : runner.artifacts ? (body.source ? {} : { artifact: { ...keep("starter.wasm", new Blob([COMPONENT_HEAD])), size: 29_696 } }) : starter(body.preset || undefined);
      const spec: Spec = { ...code, http: { public: !!body.public }, limits: {}, permissions: {}, ...(body.preset ? { preset: body.preset } : {}), ...(body.source ? { source: body.source } : {}) };
      if (runner.tier === "process") spec.tier = "process";
      if (server) {
        // A function is a resource of its own revision (not staged): on the canvas at once.
        (server.state.resources[envId] ??= []).push({ id, environmentId: envId, kind: "function", name, hostname: "", internalHost: "", icon: { kind: "lucide", value: "square-function" }, position: body.position ?? { x: 0, y: 0 }, references: [], volumes: [], config: {} });
        server.persist();
      }
      const fn: Fn = { view: view(id, name, envId, projectId, runner.id, spec), invocations: [] };
      fn.view.revision = 1;
      st.fns.set(id, fn);
      const d = body.deploy === false ? undefined : deploy(fn);
      return clone({ function: fn.view, revision: 1, deployment: d, warnings: [] });
    },
    get: async (id: string) => clone(find(id).view), // with its code: it is in this browser already
    code: async (id: string) => clone([...(find(id).view.spec.files ?? []), ...(find(id).view.code?.files ?? [])]),
    check: async (id: string, body: FunctionSave, signal?: AbortSignal) => {
      signal?.throwIfAborted();
      return checkSpec(find(id), body);
    },
    save: async (id: string, body: FunctionSave) => save(id, body),
    putArtifact: async (id: string, file: File, o?: UploadOptions) => {
      const f = find(id).view;
      if (fetchedSource(f.spec) && runnerOf(f.runner).artifacts)
        throw new ApiError(409, "The component comes from elsewhere", `${f.name} takes its component from its source (${f.spec.source!.kind}) at every deploy, so an uploaded one would be replaced by the next. Set the source to Manual first (Settings → Source), then upload again.`, "source_not_manual");
      const artifact = await receive(id, file, o);
      return save(id, { spec: { ...find(id).view.spec, artifact }, deploy: true });
    },
    uploadArtifact: receive,
    artifact: async (id: string, deploymentId?: string) => {
      const f = find(id).view;
      const a = deploymentId && f.code?.deploymentId === deploymentId ? f.code.artifact : (f.spec.artifact ?? f.code?.artifact);
      if (!a) throw new ApiError(404, "No component yet", `${f.name} has no WebAssembly component: upload one, or deploy it so that its source is fetched.`, "no_artifact");
      return st.components.get(a.manifest) ?? new Blob([COMPONENT_HEAD], { type: "application/wasm" }); // a fetched one: its first bytes stand in
    },
    test: async (id: string, body: FunctionTest) => {
      const fn = find(id);
      const f = fn.view;
      if (!f.serving) throw new ApiError(409, "Not deployed yet", "Tests call the deployed code, and this function has none. Deploy it (⌘S), then run the test again.", "not_deployed");
      const method = body.method || "GET";
      const path = body.path || "/";
      const echo = { trigger: body.trigger || "http", method, path, query: body.query ?? "", headers: body.headers ?? {}, body: body.body ?? null, messages: body.messages ?? undefined, cron: body.cron || undefined, revision: f.serving.revision };
      const inv: Invocation = {
        id: `inv_${rnd(10)}`,
        functionId: id,
        deploymentId: f.serving.id,
        at: now(),
        durationMs: 3 + Math.round(Math.random() * 25),
        status: 200,
        trigger: "test",
        method,
        path,
        logs: [`${method} ${path}`, "200 OK"],
      };
      fn.invocations.unshift(inv);
      log(id, `test ${method} ${path} → 200 in ${inv.durationMs} ms`);
      emit(f.environmentId, "function.invocation", inv.id, inv);
      return clone({ status: 200, headers: { "content-type": "application/json" }, body: JSON.stringify(echo, null, 2), base64: false, invocation: inv });
    },
    testSocket: async (id: string): Promise<SocketLike> =>
      echoSocket((inv) => {
        const fn = find(id);
        const full: Invocation = { ...inv, id: `inv_${rnd(10)}`, functionId: id, deploymentId: fn.view.serving?.id, at: now(), trigger: "test" };
        fn.invocations.unshift(full);
        log(id, `test GET ${inv.path} → ${inv.status} in ${inv.durationMs} ms${inv.detail ? ` (${inv.detail})` : ""}`);
        emit(fn.view.environmentId, "function.invocation", full.id, full);
        return full;
      }, !!find(id).view.serving),
    invocations: async (id: string, after?: string, limit = 50) => {
      const all = find(id).invocations;
      const from = after ? all.findIndex((x) => x.id === after) + 1 : 0;
      const items = all.slice(from, from + limit);
      return { items: clone(items), next: from + limit < all.length ? items[items.length - 1]?.id : undefined };
    },
    connections: async (id: string) => {
      const f = find(id).view;
      return clone(mockConnections(server?.state, f, runnerOf(f.runner)));
    },
    runnerLogs: async (id: string, after = 0) => {
      const lines = st.logs.filter((l) => l.function_id === id && l.seq > after);
      return { lines: clone(lines), nextSeq: (st.logs[st.logs.length - 1]?.seq ?? 0) + 1 };
    },
    queues: async (envId: string) => {
      const names = new Set<string>();
      const consumers = new Map<string, { functionId: string; name: string; batchSize?: number }[]>();
      for (const fn of st.fns.values())
        if (fn.view.environmentId === envId)
          for (const c of fn.view.spec.queues ?? []) {
            names.add(c.queue);
            (consumers.get(c.queue) ?? consumers.set(c.queue, []).get(c.queue)!).push({ functionId: fn.view.id, name: fn.view.name, batchSize: c.batchSize });
          }
      for (const k of st.queues.keys()) if (k.startsWith(`${envId}/`)) names.add(k.slice(envId.length + 1));
      return [...names].sort().map((name) => {
        const m = st.queues.get(queueKey(envId, name)) ?? [];
        const n = (s: string) => m.filter((x) => x.state === s).length;
        return { name, queue: name, consumers: consumers.get(name) ?? [], ready: n("ready"), inflight: n("inflight"), dead: n("dead"), delayed: 0, oldestReadyAt: m.find((x) => x.state === "ready")?.createdAt };
      });
    },
    send: async (envId: string, name: string, messages: unknown[]) => {
      const q = queueOf(envId, name);
      const ids = messages.map((body) => {
        const id = `msg_${rnd(10)}`;
        q.push({ id, body, state: "ready", attempts: 0, maxAttempts: 3, createdAt: now(), visibleAt: now() });
        return id;
      });
      return { ids };
    },
    messages: async (envId: string, name: string, state?: QueueMessageView["state"]) => clone((st.queues.get(queueKey(envId, name)) ?? []).filter((m) => !state || m.state === state)),
    redrive: async (envId: string, name: string) => {
      const dead = (st.queues.get(queueKey(envId, name)) ?? []).filter((m) => m.state === "dead");
      for (const m of dead) Object.assign(m, { state: "ready", attempts: 0, visibleAt: now(), lastError: undefined });
      return { count: dead.length };
    },
    purge: async (envId: string, name: string, state: "ready" | "dead") => {
      const q = st.queues.get(queueKey(envId, name)) ?? [];
      const keep = q.filter((m) => m.state !== state);
      st.queues.set(queueKey(envId, name), keep);
      return { count: q.length - keep.length };
    },
  };
}

type Record_ = (inv: Omit<Invocation, "id" | "functionId" | "at" | "trigger">) => Invocation;

/**
 * The test socket's mock: an echo function speaking the bridge protocol
 * (core/api/ops_functions_socket.go). A path containing "nope" is refused
 * with 404; sending "close" makes the function close with 1000, "crash" drops
 * it (1006), anything else is echoed back.
 */
function echoSocket(record: Record_, deployed: boolean): SocketLike {
  const started = Date.now();
  const n = { in: 0, out: 0, bin: 0, bout: 0 };
  let path = "/";
  let protocol = "";
  const s: SocketLike = {
    binaryType: "arraybuffer",
    readyState: 0,
    onopen: null,
    onmessage: null,
    onclose: null,
    onerror: null,
    send(raw) {
      const m = JSON.parse(String(raw)) as { type: string; path?: string; protocols?: string[]; data?: string; binary?: boolean; code?: number; reason?: string };
      if (m.type === "open") {
        path = m.path || "/";
        if (!deployed) return later(() => (reply({ type: "error", errorCode: "not_deployed", title: "Not deployed", detail: "The function has no running deployment: deploy it first (⌘S)." }), end(1008)));
        if (path.includes("nope")) {
          const body = JSON.stringify({ title: "Not Found", detail: `No route for ${path}` });
          const inv = record({ method: "GET", path, status: 404, durationMs: 4, error: "The function answered 404 Not Found instead of accepting the WebSocket." });
          return later(() => (reply({ type: "refused", status: 404, headers: { "content-type": "application/json" }, body, invocation: inv }), end(1000)));
        }
        protocol = m.protocols?.[0] ?? "";
        return later(() => {
          reply({ type: "open", protocol, status: 101, headers: { upgrade: "websocket" } });
          out(JSON.stringify({ hello: "welcome to the echo function", path }), false);
        }, 180);
      }
      if (m.type === "close") return later(() => closed(m.code ?? 1000, m.reason ?? "", "client"));
      if (m.type === "send") {
        const size = m.binary ? Math.floor(((m.data ?? "").length * 3) / 4) : new TextEncoder().encode(m.data ?? "").length;
        n.in++;
        n.bin += size;
        if (!m.binary && m.data === "close") return later(() => closed(1000, "bye", "function"));
        if (!m.binary && m.data === "crash") return later(() => closed(1006, "the function's runtime process dropped the connection (exit status 1)", "function"));
        later(() => out(m.data ?? "", !!m.binary), 40);
      }
    },
    close() {
      end(1000);
    },
  };
  const later = (f: () => void, ms = 20) => void setTimeout(f, ms);
  const reply = (m: unknown) => s.readyState === 1 && s.onmessage?.({ data: JSON.stringify(m) } as MessageEvent);
  const out = (data: string, binary: boolean) => {
    n.out++;
    n.bout += binary ? Math.floor((data.length * 3) / 4) : new TextEncoder().encode(data).length;
    reply({ type: "message", data, binary, at: Date.now() });
  };
  const end = (code: number) => {
    if (s.readyState >= 2) return;
    (s as { readyState: number }).readyState = 3;
    s.onclose?.({ code, reason: "" } as CloseEvent);
  };
  const closed = (code: number, reason: string, by: string) => {
    const detail = `WebSocket: ${n.in} in, ${n.out} out, closed ${code} by ${by}`;
    const inv = record({
      method: "GET",
      path,
      status: 101,
      durationMs: Date.now() - started,
      detail,
      error: code === 1006 ? `The connection to the function dropped: ${reason}` : undefined,
      websocket: { protocol: protocol || undefined, messagesIn: n.in, messagesOut: n.out, bytesIn: n.bin, bytesOut: n.bout, closeCode: code, closeReason: reason || undefined, closedBy: by as "client" },
    });
    reply({ type: "closed", code, reason, by, invocation: inv });
    end(1000);
  };
  later(() => {
    (s as { readyState: number }).readyState = 1;
    s.onopen?.(new Event("open"));
  });
  return s;
}
