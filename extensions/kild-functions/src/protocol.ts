// Messages between the extension and the Kild panel (a webview).
import type { DevCopy, Invocation, LogLine, TestBody, TestResult } from "./api";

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
  agent: { busy: boolean; items: { role: string; text: string }[]; changed: string[]; canUndo: boolean; error?: string };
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
  | { type: "ask"; text: string }
  | { type: "undoAgent" }
  | { type: "newConversation" }
  | { type: "test"; body: TestBody; target: "development" | "deployed" }
  | { type: "logs" }
  | { type: "cancelTest" }
  | { type: "dashboard" }
  | { type: "reload" };

export type ToPanel = { type: "state"; state: PanelState } | { type: "focus"; section: "agent" | "test" | "deploy" };
