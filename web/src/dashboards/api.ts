// Dashboards (core/api/ops_monitors_dashboards.go). Ids: a custom id,
// builtin-project, or builtin-service-<resource id>; built-ins answer 409
// (code "builtin") to writes.
import * as sdk from "@/gen/api/sdk.gen";
import type { Dashboard as DashboardView } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";
import type { Dashboard, DashboardInput } from "./types";

export interface DashboardsApi {
  /** Built-in first, then custom ones by name; panels left out. */
  list(projectId: string): Promise<Dashboard[]>;
  get(projectId: string, id: string): Promise<Dashboard>;
  create(projectId: string, d: DashboardInput): Promise<Dashboard>;
  update(projectId: string, id: string, d: DashboardInput): Promise<Dashboard>;
  /** `confirm` is the dashboard's name. */
  remove(projectId: string, id: string, confirm: string): Promise<void>;
  duplicate(projectId: string, id: string, opts: { name?: string; shared?: boolean }): Promise<Dashboard>;
}

const fix = (d: DashboardView): Dashboard => ({ ...d, panels: arr(d.panels), range: d.range as Dashboard["range"], shared: !!d.shared });
const one = (id: string, dashboardId: string) => ({ ...o, path: { id, dashboardId } });

const live: DashboardsApi = {
  list: async (p) => arr((await sdk.listDashboards({ ...o, path: { id: p } })).data.items).map(fix),
  get: async (p, id) => fix((await sdk.getDashboard(one(p, id))).data),
  create: async (p, d) => fix((await sdk.createDashboard({ ...o, path: { id: p }, body: d as DashboardView })).data),
  update: async (p, id, d) => fix((await sdk.updateDashboard({ ...one(p, id), body: d as DashboardView })).data),
  remove: async (p, id, confirm) => void (await sdk.deleteDashboard({ ...one(p, id), query: { confirm } })),
  duplicate: async (p, id, opts) => fix((await sdk.duplicateDashboard({ ...one(p, id), body: opts })).data),
};

const b = backendOf<DashboardsApi>(live, () => import("./mock").then((m) => m.mockDashboards()));
export const dashboardsApi = b.api;
/** Tests: replace the backend. */
export const setDashboardsApi = b.setOverride;
