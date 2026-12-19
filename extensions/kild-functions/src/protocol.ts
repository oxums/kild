// Messages between the extension and the Kild webviews (the Test view and the Kild Agent tab).
import type { DevCopy, Invocation, LogLine, TestBody, TestResult } from "./api";
import type { AgentContext } from "./logic";

/** One file an agent answer changed, with its +/- line counts. */
export interface ChangedFile {
  path: string;
  kind: "added" | "modified" | "deleted";
  added: number;
  removed: number;
}

/** One row of the agent conversation. error rows are local: a request that failed, with Retry. */
export interface AgentItem {
  role: "user" | "assistant" | "error";
  text: string;
  at: number;
  context?: AgentContext[];
  changed?: ChangedFile[];
  /** This answer's edit can still be undone (only the latest edit can). */
  undo?: boolean;
  /** The edit was undone. */
  undone?: boolean;
}

export interface AgentState {
  busy: boolean;
  /** When the current request started (the Thinking row's timer). */
  since?: number;
  title?: string;
  items: AgentItem[];
  history: { id: string; title: string; at: number; count: number }[];
  /** What the agent asks: the coding tasks' provider and model (ai.coding.*). */
  model?: { label: string; detail: string; problem?: string };
  /** The function's file paths: `a.ts` in an answer links to the file. */
  files: string[];
  sendOnEnter: boolean;
  /** How many sent requests Up and Down recall (kild.agent.promptHistory). */
  promptHistory: number;
}

export interface PanelState {
  ready: boolean;
  error?: string;
  name: string;
  dirty: boolean;
  stale: boolean;
  head: number;
  serving?: { revision: number; state: string };
  latest?: { revision: number; state: string };
  changes: { created: string[]; changed: string[]; deleted: string[] };
  deploying: boolean;
  check: { state: "idle" | "checking" | "done"; errors: string[]; warnings: string[]; error?: string };
  invocations: (Invocation & { dev: boolean })[];
  test: {
    busy: boolean;
    target: "development" | "deployed";
    result?: TestResult;
    error?: string;
    processTier: boolean;
    /** A process runner building and starting the development copy (before the test runs). */
    build?: { state: DevCopy["state"]; message?: string; lines: LogLine[]; since: number };
  };
  agent: AgentState;
  logs: { busy: boolean; lines: LogLine[]; error?: string };
  spinnerDelay: number;
}

export type FromPanel =
  | { type: "ready" }
  | { type: "deploy" }
  | { type: "discard" }
  | { type: "review" }
  | { type: "diff"; path: string }
  | { type: "open"; path: string }
  | { type: "ask"; text: string; context: AgentContext[] }
  | { type: "retry" }
  | { type: "undoAgent" }
  | { type: "reviewAgent" }
  | { type: "newConversation" }
  | { type: "resume"; id: string }
  | { type: "history" }
  | { type: "copy"; text: string }
  | { type: "openAt"; path: string; line?: number }
  | { type: "aiSettings" }
  | { type: "test"; body: TestBody; target: "development" | "deployed" }
  | { type: "logs" }
  | { type: "cancelTest" }
  | { type: "dashboard" }
  | { type: "reload" };

export type ToPanel =
  | { type: "state"; state: PanelState }
  | { type: "focus"; section: "agent" | "test" | "deploy" }
  /** Add a context chip to the agent's composer (Ask Agent from a selection or a file). */
  | { type: "context"; add: AgentContext }
  /** Put text in the agent's composer (edit and resend). */
  | { type: "prefill"; text: string };
