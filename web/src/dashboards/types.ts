// Shapes of core/monitors/dashboards.go, from the generated client (`bun run gen:api`).
// Narrowed where ./api.ts normalizes (panels never null) and to the ranges the server accepts.
import type * as G from "@/gen/api/types.gen";

export type Panel = G.Panel;
export type PanelKind = Panel["kind"];
export type Signal = Panel["signal"];
export type Unit = NonNullable<Panel["unit"]>;
export type DashRange = "5m" | "15m" | "1h" | "6h" | "24h" | "7d" | "30d";

export type Dashboard = Omit<G.Dashboard, "panels" | "range" | "shared"> & {
  /** Left out by the list. */
  panels: Panel[];
  range?: DashRange;
  shared: boolean;
};

export type DashboardInput = Pick<Dashboard, "name" | "description" | "shared" | "serviceId" | "range" | "refreshSeconds" | "panels">;
