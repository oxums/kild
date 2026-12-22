// The coding tasks REST seam (core/api/ops_coding.go, D107). Live changes
// arrive as coding.task.updated / coding.task.deleted, and the agent's
// streamed text and tool calls as coding.task.event, on env.<id>. ?mock=1
// uses ./mock.ts, loaded on first use.
import * as sdk from "@/gen/api/sdk.gen";
import type { CodingTask, CodingTaskView, HeldFile, LoopEvent, NewTask, TaskHold } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";

export type { CodingTask, CodingTaskView, HeldFile, LoopEvent, NewTask, TaskHold };
export type TaskState = CodingTask["state"];

export interface CodingApi {
  list(envId: string): Promise<CodingTask[]>;
  get(id: string): Promise<CodingTaskView>;
  create(envId: string, body: NewTask): Promise<CodingTask>;
  cancel(id: string): Promise<CodingTask>;
  remove(id: string): Promise<void>;
  message(id: string, text: string): Promise<CodingTask>;
  propose(id: string): Promise<CodingTask>;
  /** Opens the pull request of a held change; digest: hold.digest of the change the person read (409 when it is another one by now). */
  release(id: string, digest: string): Promise<CodingTask>;
}

const live: CodingApi = {
  list: async (env) => arr((await sdk.listCodingTasks({ ...o, path: { id: env } })).data.items),
  get: async (id) => (await sdk.getCodingTask({ ...o, path: { id } })).data,
  create: async (env, body) => (await sdk.createCodingTask({ ...o, path: { id: env }, body })).data,
  cancel: async (id) => (await sdk.cancelCodingTask({ ...o, path: { id } })).data,
  remove: async (id) => void (await sdk.deleteCodingTask({ ...o, path: { id } })),
  message: async (id, text) => (await sdk.sendCodingMessage({ ...o, path: { id }, body: { text } })).data,
  propose: async (id) => (await sdk.proposeCodingTask({ ...o, path: { id } })).data,
  release: async (id, digest) => (await sdk.releaseCodingTask({ ...o, path: { id }, body: { digest } })).data,
};

const b = backendOf<CodingApi>(live, () => import("./mock").then((m) => m.mockCoding()));
/** Use this, never `live` or the mock directly. */
export const codingApi = b.api;
/** Tests: replace the backend. */
export const setCodingApi = b.setOverride;
