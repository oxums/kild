// The functions REST seam (core/api/ops_functions.go, ops_function_artifact.go
// and ops_queue.go): runners, create, read, check-as-you-type, save (and
// deploy), a component's upload and download, test-invoke, invocations, the
// runner's own log, and the environment's queues. Live:
// function.invocation and deployment.* events on env.<id>; invocation logs on
// resource.<id>.logs.
// Mock (?mock=1): ./mock.ts, loaded on first use so the live bundle never carries it.
import * as sdk from "@/gen/api/sdk.gen";
import type {
  FunctionCheck,
  FunctionConnectionsView,
  FunctionConnectionView,
  FunctionInput,
  FunctionLanguageView,
  FunctionRunnerView,
  FunctionSave,
  FunctionSaved,
  FunctionSnippetView,
  FunctionTest,
  FunctionTestResult,
  FunctionView,
  Invocation,
  QueueMessageView,
  QueueView,
  Spec,
} from "@/gen/api/types.gen";
import { putWithProgress, type UploadOptions } from "@/buckets/api";
import type { SocketLike } from "@/shell-tab/protocol";
import { arr, backendOf, o } from "@/traces/http";
import { compileApi } from "./compile-api";
import { testSocketUrl } from "./socket";

export type { FunctionCheck, FunctionConnectionsView, FunctionConnectionView, FunctionInput, FunctionLanguageView, FunctionRunnerView, FunctionSave, FunctionSaved, FunctionSnippetView, FunctionTest, FunctionTestResult, FunctionView, Invocation, QueueMessageView, QueueView, Spec };
export type FnFile = NonNullable<Spec["files"]>[number];
export type FnSource = NonNullable<Spec["source"]>;
/** A function's code as one WebAssembly component (f/wasm). */
export type FnArtifact = NonNullable<Spec["artifact"]>;
export type { FunctionCode, Origin } from "@/gen/api/types.gen";
export type FnSchedule = NonNullable<Spec["schedules"]>[number];
export type FnConsumer = NonNullable<Spec["queues"]>[number];
export type Trigger = NonNullable<FunctionTest["trigger"]>;
export type QueueState = QueueMessageView["state"];

const artifactUrl = (id: string, name: string, file: string) => `/v1/functions/${encodeURIComponent(id)}/${file}?name=${encodeURIComponent(name)}`;

const live = {
  ...compileApi,
  runners: async () => arr((await sdk.listFunctionRunners(o)).data),
  create: async (envId: string, body: FunctionInput) => (await sdk.createFunction({ ...o, path: { envId }, body })).data,
  get: async (id: string) => (await sdk.getFunction({ ...o, path: { id } })).data,
  check: async (id: string, body: FunctionSave, signal?: AbortSignal) => (await sdk.checkFunction({ ...o, path: { id }, body, signal })).data,
  save: async (id: string, body: FunctionSave) => (await sdk.saveFunction({ ...o, path: { id }, body })).data,
  test: async (id: string, body: FunctionTest) => (await sdk.testFunction({ ...o, path: { id }, body })).data,
  /** Uploads a component as the function's code and deploys it. */
  putArtifact: (id: string, file: File, opt?: UploadOptions) => putWithProgress<FunctionSaved>(artifactUrl(id, file.name, "artifact"), file, { ...opt, contentType: "application/wasm" }),
  /** Only keeps a component, for a save that names it. runner: checks it for that one instead of the function's (the save then sends it too). No Idempotency-Key: the same bytes are the same component. */
  uploadArtifact: (id: string, file: File, opt?: UploadOptions & { runner?: string }) =>
    putWithProgress<FnArtifact>(`${artifactUrl(id, file.name, "artifacts")}${opt?.runner ? `&runner=${encodeURIComponent(opt.runner)}` : ""}`, file, { ...opt, method: "POST", contentType: "application/wasm" }),
  /** Downloads the component the function has, or the one a deployment ran. */
  artifact: async (id: string, deployment?: string) => (await sdk.getFunctionArtifact({ ...o, path: { id }, query: { deployment }, parseAs: "blob" })).data as Blob,
  /** The Test tab's WebSocket bridge (socket.ts). */
  testSocket: async (id: string): Promise<SocketLike> => new WebSocket(testSocketUrl(location.href, id)),
  invocations: async (id: string, after?: string, limit?: number) => {
    const d = (await sdk.listFunctionInvocations({ ...o, path: { id }, query: { after, limit } })).data;
    return { items: arr(d.items), next: d.next };
  },
  /** What the function's token opens, with code to copy (D358). From the applied variables, not the staged ones. */
  connections: async (id: string) => (await sdk.functionConnections({ ...o, path: { id } })).data,
  runnerLogs: async (id: string, after?: number) => (await sdk.functionRunnerLogs({ ...o, path: { id }, query: { after } })).data,
  queues: async (envId: string) => arr((await sdk.listQueues({ ...o, path: { envId } })).data),
  send: async (envId: string, name: string, messages: unknown[]) => (await sdk.sendQueueMessages({ ...o, path: { envId, name }, body: { messages } })).data,
  messages: async (envId: string, name: string, state?: QueueState) => arr((await sdk.listQueueMessages({ ...o, path: { envId, name }, query: { state } })).data.items),
  redrive: async (envId: string, name: string) => (await sdk.redriveQueue({ ...o, path: { envId, name }, body: {} })).data,
  purge: async (envId: string, name: string, state: "ready" | "dead") => (await sdk.purgeQueue({ ...o, path: { envId, name }, query: { state, confirm: name } })).data,
};

export type FunctionsApi = typeof live;
const b = backendOf<FunctionsApi>(live, () => import("./mock").then((m) => m.mockFunctions()));
/** Use this, never `live` or the mock directly. */
export const functionsApi = b.api;
/** Tests: replace the backend. */
export const setFunctionsApi = b.setOverride;
