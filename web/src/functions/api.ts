// The functions REST seam (core/api/ops_functions.go and ops_queue.go): runners,
// create, read, check-as-you-type, save (and deploy), test-invoke,
// invocations, the runner's own log, and the environment's queues. Live:
// function.invocation and deployment.* events on env.<id>; invocation logs on
// resource.<id>.logs.
// shortcut: no ?mock=1 backend (src/mock has no functions); add one to ./mock.ts with backendOf when the demo needs functions.
import * as sdk from "@/gen/api/sdk.gen";
import type {
  FunctionCheck,
  FunctionInput,
  FunctionRunnerView,
  FunctionSave,
  FunctionSaved,
  FunctionTest,
  FunctionTestResult,
  FunctionView,
  Invocation,
  QueueMessageView,
  QueueView,
  Spec,
} from "@/gen/api/types.gen";
import { arr, o } from "@/traces/http";

export type { FunctionCheck, FunctionInput, FunctionRunnerView, FunctionSave, FunctionSaved, FunctionTest, FunctionTestResult, FunctionView, Invocation, QueueMessageView, QueueView, Spec };
export type FnFile = NonNullable<Spec["files"]>[number];
export type FnSchedule = NonNullable<Spec["schedules"]>[number];
export type FnConsumer = NonNullable<Spec["queues"]>[number];
export type Trigger = NonNullable<FunctionTest["trigger"]>;
export type QueueState = QueueMessageView["state"];

export const functionsApi = {
  runners: async () => arr((await sdk.listFunctionRunners(o)).data),
  create: async (envId: string, body: FunctionInput) => (await sdk.createFunction({ ...o, path: { envId }, body })).data,
  get: async (id: string) => (await sdk.getFunction({ ...o, path: { id } })).data,
  check: async (id: string, body: FunctionSave, signal?: AbortSignal) => (await sdk.checkFunction({ ...o, path: { id }, body, signal })).data,
  save: async (id: string, body: FunctionSave) => (await sdk.saveFunction({ ...o, path: { id }, body })).data,
  test: async (id: string, body: FunctionTest) => (await sdk.testFunction({ ...o, path: { id }, body })).data,
  invocations: async (id: string, after?: string, limit?: number) => {
    const d = (await sdk.listFunctionInvocations({ ...o, path: { id }, query: { after, limit } })).data;
    return { items: arr(d.items), next: d.next };
  },
  runnerLogs: async (id: string, after?: number) => (await sdk.functionRunnerLogs({ ...o, path: { id }, query: { after } })).data,
  queues: async (envId: string) => arr((await sdk.listQueues({ ...o, path: { envId } })).data),
  send: async (envId: string, name: string, messages: unknown[]) => (await sdk.sendQueueMessages({ ...o, path: { envId, name }, body: { messages } })).data,
  messages: async (envId: string, name: string, state?: QueueState) => arr((await sdk.listQueueMessages({ ...o, path: { envId, name }, query: { state } })).data.items),
  redrive: async (envId: string, name: string) => (await sdk.redriveQueue({ ...o, path: { envId, name }, body: {} })).data,
  purge: async (envId: string, name: string, state: "ready" | "dead") => (await sdk.purgeQueue({ ...o, path: { envId, name }, query: { state, confirm: name } })).data,
};
