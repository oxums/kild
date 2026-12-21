// Shapes of core/monitors (Monitor, AlertState, AlertEvent, CheckResult), from
// the generated client (`bun run gen:api`). enabled and notify are optional in
// requests (default true) but always present in answers.
import type * as G from "@/gen/api/types.gen";

export type AlertState = G.AlertState;
export type AlertStateName = AlertState["state"];
export type AlertEvent = G.AlertEvent;
export type CheckResult = G.CheckResult;

export type Monitor = Omit<G.Monitor, "enabled" | "notify" | "state"> & { enabled: boolean; notify: boolean; state?: AlertState }; // state: replaced in place by live events and the mock
export type MonitorKind = Monitor["kind"];
export type Op = NonNullable<Monitor["op"]>;
export type Severity = NonNullable<Monitor["severity"]>;
export type CheckType = NonNullable<Monitor["checkType"]>;
export type RecordType = NonNullable<Monitor["record"]>;

/** What the editor sends (create, update, test). */
export type MonitorInput = Omit<Monitor, "id" | "projectId" | "createdBy" | "createdAt" | "updatedAt" | "state">;

export interface HistoryPage {
  items: AlertEvent[];
  next?: string;
}

export interface AlertsFeed {
  active: Monitor[];
  history: AlertEvent[];
  next?: string;
}
