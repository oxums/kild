// The coding tasks REST seam (core/api/ops_coding.go, D107). Live changes
// arrive as coding.task.updated / coding.task.deleted, the agent's streamed
// text and tool calls as coding.task.event, the messages that it has not read
// as coding.task.queue, and the hosts it asks for as coding.access.asked and
// .answered, on env.<id>. ?mock=1 uses ./mock.ts, loaded on first use.
import * as sdk from "@/gen/api/sdk.gen";
import type { AccessAsk, CodingAccess, CodingTask, CodingTaskView, HeldFile, LoopEvent, NewTask, QueuedMessage, TaskHold } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";

export type { AccessAsk, CodingAccess, CodingTask, CodingTaskView, HeldFile, LoopEvent, NewTask, QueuedMessage, TaskHold };
export type TaskState = CodingTask["state"];
export type Answer = "allow" | "deny" | "always";

export interface CodingApi {
  list(envId: string): Promise<CodingTask[]>;
  get(id: string): Promise<CodingTaskView>;
  create(envId: string, body: NewTask): Promise<CodingTask>;
  cancel(id: string): Promise<CodingTask>;
  remove(id: string): Promise<void>;
  /** Says something to a workspace. An agent at work reads it at its next step; now: it stops what it does, and reads all that waits ("": without anything new). */
  message(id: string, text: string, now?: boolean): Promise<CodingTask>;
  /** Takes back a message that the agent has not read. */
  drop(id: string, messageId: string): Promise<void>;
  /** Ends the answer the agent is giving; the workspace stays. */
  stop(id: string): Promise<CodingTask>;
  propose(id: string): Promise<CodingTask>;
  /** Answers for a host that the sandbox asks for. always: for every task of the project. revoke: takes back what was allowed for this one. */
  answer(id: string, askId: string, answer: Answer | "revoke"): Promise<AccessAsk>;
  /** Opens the pull request of a held change; digest: hold.digest of the change the person read (409 when it is another one by now). */
  release(id: string, digest: string): Promise<CodingTask>;
}

const live: CodingApi = {
  list: async (env) => arr((await sdk.listCodingTasks({ ...o, path: { id: env } })).data.items),
  get: async (id) => (await sdk.getCodingTask({ ...o, path: { id } })).data,
  create: async (env, body) => (await sdk.createCodingTask({ ...o, path: { id: env }, body })).data,
  cancel: async (id) => (await sdk.cancelCodingTask({ ...o, path: { id } })).data,
  remove: async (id) => void (await sdk.deleteCodingTask({ ...o, path: { id } })),
  message: async (id, text, now) => (await sdk.sendCodingMessage({ ...o, path: { id }, body: { text, now } })).data,
  drop: async (id, messageId) => void (await sdk.dropCodingMessage({ ...o, path: { id, messageId } })),
  stop: async (id) => (await sdk.stopCodingTask({ ...o, path: { id } })).data,
  propose: async (id) => (await sdk.proposeCodingTask({ ...o, path: { id } })).data,
  answer: async (id, askId, answer) => (await sdk.answerCodingAccess({ ...o, path: { id, askId }, body: { answer } })).data,
  release: async (id, digest) => (await sdk.releaseCodingTask({ ...o, path: { id }, body: { digest } })).data,
};

const b = backendOf<CodingApi>(live, () => import("./mock").then((m) => m.mockCoding()));
/** Use this, never `live` or the mock directly. */
export const codingApi = b.api;
/** Tests: replace the backend. */
export const setCodingApi = b.setOverride;
