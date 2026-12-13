// Monitors and alerts (core/api/ops_monitors.go).
import * as sdk from "@/gen/api/sdk.gen";
import type { Monitor as MonitorView } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";
import type { AlertsFeed, AlertState, CheckResult, HistoryPage, Monitor, MonitorInput } from "./types";

export interface MonitorsApi {
  list(projectId: string): Promise<Monitor[]>;
  get(projectId: string, id: string): Promise<Monitor>;
  create(projectId: string, m: MonitorInput): Promise<Monitor>;
  update(projectId: string, id: string, m: MonitorInput): Promise<Monitor>;
  /** `confirm` is the monitor's name. */
  remove(projectId: string, id: string, confirm: string): Promise<void>;
  /** Evaluates an unsaved monitor once. */
  test(projectId: string, m: MonitorInput): Promise<CheckResult>;
  /** Evaluates a saved monitor now without changing its state. */
  run(projectId: string, id: string): Promise<CheckResult>;
  ack(projectId: string, id: string, on: boolean): Promise<AlertState>;
  silence(projectId: string, id: string, by: { until?: string; durationSeconds?: number }): Promise<AlertState>;
  unsilence(projectId: string, id: string): Promise<AlertState>;
  history(projectId: string, id: string, q: { cursor?: string; limit?: number }): Promise<HistoryPage>;
  alerts(projectId: string, q: { cursor?: string; limit?: number }): Promise<AlertsFeed>;
}

/** The server always sends enabled and notify; they are optional only in requests. */
const fix = (m: MonitorView): Monitor => ({ ...m, enabled: m.enabled ?? true, notify: m.notify ?? true });
const proj = (id: string) => ({ ...o, path: { id } });
const one = (id: string, monitorId: string) => ({ ...o, path: { id, monitorId } });
const body = (m: MonitorInput) => m as MonitorView; // readOnly fields are filled by the server

const live: MonitorsApi = {
  list: async (p) => arr((await sdk.listMonitors(proj(p))).data.items).map(fix),
  get: async (p, id) => fix((await sdk.getMonitor(one(p, id))).data),
  create: async (p, m) => fix((await sdk.createMonitor({ ...proj(p), body: body(m) })).data),
  update: async (p, id, m) => fix((await sdk.updateMonitor({ ...one(p, id), body: body(m) })).data),
  remove: async (p, id, confirm) => void (await sdk.deleteMonitor({ ...one(p, id), query: { confirm } })),
  test: async (p, m) => (await sdk.testMonitor({ ...proj(p), body: body(m) })).data,
  run: async (p, id) => (await sdk.runMonitor(one(p, id))).data,
  ack: async (p, id, on) => (on ? (await sdk.ackMonitor(one(p, id))).data : (await sdk.unackMonitor(one(p, id))).data),
  silence: async (p, id, by) => (await sdk.silenceMonitor({ ...one(p, id), body: by })).data,
  unsilence: async (p, id) => (await sdk.unsilenceMonitor(one(p, id))).data,
  history: async (p, id, q) => {
    const { data } = await sdk.monitorHistory({ ...one(p, id), query: q });
    return { items: arr(data.items), next: data.next || undefined };
  },
  alerts: async (p, q) => {
    const { data } = await sdk.projectAlerts({ ...proj(p), query: q });
    return { active: arr(data.active).map(fix), history: arr(data.history), next: data.next || undefined };
  },
};

const b = backendOf<MonitorsApi>(live, () => import("./mock").then((m) => m.mockMonitors()));
export const monitorsApi = b.api;
/** Tests: replace the backend. */
export const setMonitorsApi = b.setOverride;
