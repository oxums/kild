// Pure helpers for right-sizing and capacity (D214): how a suggestion reads,
// which come first, what their menus hold, and how capacity bars are scaled.
import { Ban, Clipboard, Copy, EyeOff, HelpCircle, Rocket } from "lucide-react";
import { bytes } from "@/lib/format";
import type { MenuEntry } from "@/ui/menu-types";
import type { InsightDim, InsightSuggestion } from "./api";

/** A value of a suggestion's dimension, in the UI's machine format. */
export function valueText(sg: Pick<InsightSuggestion, "dimension">, v: number): string {
  switch (sg.dimension) {
    case "memory":
      return v > 0 ? bytes(v) : "none";
    case "cpu":
      return v > 0 ? `${+v.toFixed(2)} vCPU` : "none";
    case "replicas":
      return `${Math.round(v)}`;
    default:
      return v > 0 ? "on" : "off";
  }
}

const dimWords: Record<string, string> = { memory: "Memory limit", cpu: "CPU limit", replicas: "Replicas", sleep: "Sleep when idle" };

/** "Memory limit", "CPU limit"… */
export const dimLabel = (sg: Pick<InsightSuggestion, "dimension">) => dimWords[sg.dimension] ?? sg.dimension;

/** The change: from and to, with "new" when there was no limit. */
export function changeText(sg: InsightSuggestion): { from: string; to: string; tag?: string } {
  if (sg.direction === "new") return { from: "none", to: valueText(sg, sg.suggested), tag: "new" };
  return { from: valueText(sg, sg.current), to: valueText(sg, sg.suggested) };
}

/** The evidence line under the change: peak and window, kills, runs. */
export function evidenceText(sg: InsightSuggestion, windowDays: number): string {
  const e = sg.evidence;
  const days = `${windowDays} ${windowDays === 1 ? "day" : "days"}`;
  if (sg.oom && e.oomKills) return `killed for memory ${e.oomKills === 1 ? "once" : `${e.oomKills} times`} in ${days}`;
  switch (sg.dimension) {
    case "memory":
      return e.runs ? `peak ${bytes(e.peak)} over ${e.runs} runs` : `peak ${bytes(e.peak)} in ${days}`;
    case "cpu":
      return `p${e.pctOf} ${+e.percentile.toFixed(2)} vCPU, peak ${+e.peak.toFixed(2)} in ${days}`;
    case "replicas":
      return `every replica idle in ${days}`;
    default:
      return `no requests in ${days}`;
  }
}

/** Kills first, then raises (risk), then the rest by how much they change. */
export function sortSuggestions(list: InsightSuggestion[]): InsightSuggestion[] {
  const rank = (s: InsightSuggestion) => (s.oom ? 0 : s.direction === "raise" ? 1 : s.direction === "new" ? 2 : 3);
  const size = (s: InsightSuggestion) => (s.current > 0 ? Math.abs(s.current - s.suggested) / s.current : 1);
  return [...list].sort((a, b) => rank(a) - rank(b) || size(b) - size(a) || a.name.localeCompare(b.name) || a.dimension.localeCompare(b.dimension));
}

/** The text Copy puts on the clipboard: the summary and the reasoning. */
export function copyText(sg: InsightSuggestion): string {
  return [sg.summary, ...(sg.why ?? []).map((w) => `- ${w}`), ...(sg.warnings ?? []).map((w) => `! ${w}`), sg.quota ? `! ${sg.quota}` : ""].filter(Boolean).join("\n");
}

export interface SuggestionActions {
  apply(): void;
  dismiss(days?: number): void;
  dismissForGood(): void;
  why(): void;
  copy(): void;
  copyId(): void;
}

/** The context menu of a suggestion (row, chip): the fastest actions first. */
export function suggestionMenu(sg: InsightSuggestion, dismissDays: number, a: SuggestionActions, canStage: boolean): MenuEntry[] {
  return [
    {
      kind: "item",
      id: "apply",
      label: sg.staged ? "Stage again…" : "Apply…",
      icon: Rocket,
      disabled: canStage ? false : "You can't edit this environment",
      onSelect: a.apply,
    },
    { kind: "item", id: "why", label: "Why?", icon: HelpCircle, onSelect: a.why },
    { kind: "separator" },
    { kind: "item", id: "dismiss", label: `Dismiss for ${dismissDays} days`, icon: EyeOff, disabled: canStage ? false : "You can't edit this environment", onSelect: () => a.dismiss() },
    {
      kind: "item",
      id: "dismiss-good",
      label: "Dismiss for good",
      icon: Ban,
      disabled: canStage ? false : "You can't edit this environment",
      onSelect: a.dismissForGood,
    },
    { kind: "separator" },
    { kind: "item", id: "copy", label: "Copy", icon: Clipboard, shortcut: ["mod", "c"], onSelect: a.copy },
    { kind: "item", id: "copy-id", label: "Copy id", icon: Copy, onSelect: a.copyId },
  ];
}

/** A capacity bar's scale: 100% of the track is capacity, or more when the node is overcommitted (never clamped). */
export function barScale(d: InsightDim): number {
  return Math.max(100, d.committedPct, d.usedPct, d.limitsPct);
}

/** Width in % of the track for a share of capacity. */
export const barWidth = (pct: number, scale: number) => `${Math.max(0, Math.min(100, (pct / scale) * 100)).toFixed(2)}%`;

/** "12 days", "under a day", or the reason there is no date. */
export function daysLeftText(days: number | undefined, growing: boolean): string {
  if (!growing || days === undefined) return "Not growing";
  if (days < 1) return "Under a day";
  const n = Math.round(days);
  return `${n} ${n === 1 ? "day" : "days"}`;
}

/** A polyline for a small chart, y flipped, padded so the stroke is never clipped. */
export function sparkPath(points: { t: number; v: number }[], w: number, h: number, top?: number): string {
  const first = points[0];
  const last = points.at(-1);
  if (points.length < 2 || !first || !last) return "";
  const t0 = first.t;
  const t1 = last.t;
  const hi = Math.max(top ?? 0, ...points.map((p) => p.v)) || 1;
  const x = (t: number) => (t1 === t0 ? 0 : ((t - t0) / (t1 - t0)) * w);
  const y = (v: number) => 1 + (1 - v / hi) * (h - 2);
  return points.map((p, i) => `${i ? "L" : "M"}${x(p.t).toFixed(1)},${y(p.v).toFixed(1)}`).join("");
}

/** Where a value sits on the same scale as sparkPath (for the limit lines). */
export function sparkY(v: number, points: { v: number }[], h: number, top?: number): number {
  const hi = Math.max(top ?? 0, ...points.map((p) => p.v)) || 1;
  return 1 + (1 - v / hi) * (h - 2);
}
