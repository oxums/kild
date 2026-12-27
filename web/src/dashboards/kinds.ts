// Panel kinds' icons and names, shared by the dashboard grid, its menus and the panel editor.
import { AreaChart, BarChart3, ChartColumnBig, ChartPie, Grid3x3, Hash, Layers, LineChart, Percent, ScrollText, Table2, Waypoints } from "lucide-react";
import { ChartStep } from "./Breakdown";
import type { PanelKind } from "./types";

export const kindIcon: Record<PanelKind, typeof LineChart> = { line: LineChart, area: AreaChart, bar: BarChart3, stacked: Layers, step: ChartStep, indexed: Percent, pie: ChartPie, table: Table2, stat: Hash, logs: ScrollText, traces: Waypoints, heatmap: Grid3x3, histogram: ChartColumnBig };
export const KIND_LABEL: Record<PanelKind, string> = { line: "Line chart", area: "Area chart", bar: "Bar chart", stacked: "Stacked area", step: "Step line", indexed: "Indexed", pie: "Donut", table: "Table", stat: "Stat", logs: "Logs", traces: "Traces", heatmap: "Heatmap", histogram: "Histogram" };
