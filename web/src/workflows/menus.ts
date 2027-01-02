// The menus of a run, a workflow, a service with workflows and an environment:
// the one thing that helps now first, what ends something last. What cannot be
// done stays in place with the reason, so nothing jumps.
import { ArrowRightToLine, Ban, Braces, ChartSpline, CirclePause, CirclePlay, Clock, Copy, GalleryVerticalEnd, Inbox, KeyRound, Link2, ListFilter, ListOrdered, PanelRightOpen, Play, RefreshCw, RotateCcw, ScrollText, Send, Settings, StepForward, Undo2, Waypoints, Webhook } from "lucide-react";
import { AgentIcon } from "@/assistant/AgentIcon";
import { mentionItem, workflowMention } from "@/assistant/mention-menu";
import type { MenuEntry } from "@/ui/menu-types";
import type { RunQuery } from "./api";
import { fitting, isOver, mainAction, noAct, shortId, statusesFor, type FlowSearch, type RunTab } from "./logic";
import * as ops from "./ops";
import type { BulkAction, RunAction, Workflow, WorkflowApp, WorkflowLineKey, WorkflowOldVersion, WorkflowPausedEnv, WorkflowRun, WorkflowRunView, WorkflowStep } from "./types";

/** What only a screen can do, and who is there. */
export interface FlowUi {
  projectId: string;
  /** The list's keys work here, so the entries show them. */
  keys: boolean;
  /** Why this person may not change workflows there, or false. */
  no(envId: string): string | false;
  /** The same for a new token, which takes more. */
  noToken(envId: string): string | false;
  envName(envId: string): string;
  /** Opens a run. */
  open(run: string): void;
  show(s: Partial<FlowSearch>): void;
  askStart(w?: Workflow): void;
  askEvent(envId?: string, name?: string): void;
  askRotate(a: Pick<WorkflowApp, "serviceId" | "serviceName">): void;
  /** Asks for the secret of its webhook. */
  askSecret(w: Workflow): void;
  /** Asks what to send to its webhook. */
  askTest(w: Workflow): void;
}

const sep: MenuEntry = { kind: "separator" };
const key = (ui: FlowUi, k: string) => (ui.keys ? [k] : undefined);

const LOOK: Record<RunAction, [string, typeof Ban, string?]> = {
  retry: ["Retry the failed step", RotateCcw, "r"],
  resume: ["Continue", CirclePlay, "p"],
  pause: ["Pause", CirclePause, "p"],
  rerun: ["Run again…", Play],
  move: ["Move to the current version…", ArrowRightToLine],
  cancel: ["Cancel…", Ban, "delete"],
};

/** r: with its steps where the menu is its sheet's. inside: that sheet. */
export function runMenu(r: WorkflowRun | WorkflowRunView, ui: FlowUi, inside = false): MenuEntry[] {
  const no = ui.no(r.environmentId);
  const item = (a: RunAction): MenuEntry => {
    const [label, icon, k] = LOOK[a];
    return { kind: "item", label, icon, shortcut: k ? key(ui, k) : undefined, danger: a === "cancel", disabled: no || noAct(r, a), onSelect: () => void ops.act(ui.projectId, r, a).then((v) => v && a === "rerun" && ui.open(v.id)) };
  };
  const first = "timeline" in r ? mainAction(r) : r.status === "failed" && !r.undo ? "retry" : r.status === "paused" || r.status === "stopped" ? "resume" : isOver(r) ? "rerun" : "pause";
  // Pause and Continue are one place: only one of them ever fits.
  const rest = (["retry", r.status === "paused" || r.status === "stopped" ? "resume" : "pause", "rerun", "move"] as const).filter((a) => a !== first);
  return [
    ...(inside ? [] : [{ kind: "item" as const, label: "Open", icon: PanelRightOpen, shortcut: ["enter"], onSelect: () => ui.open(r.id) }, sep]),
    item(first),
    ...rest.map(item),
    sep,
    { kind: "item", label: "Show logs", icon: ScrollText, disabled: r.deploymentId ? false : "It has not begun in any version yet", onSelect: () => ops.showLogs(ui.projectId, r) },
    { kind: "item", label: "Show trace", icon: Waypoints, disabled: inside && "traceId" in r && !r.traceId && "Traces of workflows are off here, or this run was left out (workflows.traces.sample)", onSelect: () => void ops.showRunTrace(ui.projectId, r) },
    { kind: "item", label: "Look into it", icon: AgentIcon, onSelect: () => ops.lookInto(ui.projectId, r) },
    mentionItem(workflowMention(ui.projectId, r)),
    {
      kind: "submenu",
      label: "Copy",
      icon: Copy,
      items: [
        { kind: "item", label: "Input", icon: Braces, onSelect: () => ops.copyInput(ui.projectId, r) },
        { kind: "item", label: "Link", icon: Link2, onSelect: () => ops.copyLink(ui.projectId, r) },
        { kind: "item", label: "Id", icon: Copy, onSelect: () => ops.copyId(r) },
      ],
    },
    sep,
    item("cancel"),
  ];
}

/** One step of a run. */
export function stepMenu(r: WorkflowRunView, s: WorkflowStep, ui: FlowUi, toggle: () => void, open: boolean, jump: (position: number) => void): MenuEntry[] {
  // The step that undid this one, or the one that this undoes.
  const other = s.undoes ?? r.timeline.find((x) => x.undoes === s.position)?.position;
  return [
    { kind: "item", label: open ? "Close" : "Details", icon: PanelRightOpen, shortcut: ["enter"], onSelect: toggle },
    { kind: "item", label: "Run again from here…", icon: StepForward, disabled: ui.no(r.environmentId) || (!!s.busy && "It runs right now") || (!!r.undo && "Its steps were undone. Run the whole run again"), onSelect: () => void ops.act(ui.projectId, r, "rerun", s).then((v) => v && ui.open(v.id)) },
    ...(s.runId ? [{ kind: "item" as const, label: "Open its run", icon: PanelRightOpen, onSelect: () => ui.open(s.runId!) }] : []),
    ...(other ? [{ kind: "item" as const, label: s.undoes ? "Go to the step it undoes" : "Go to its undo", icon: Undo2, onSelect: () => jump(other) }] : []),
    sep,
    { kind: "item", label: "Show logs", icon: ScrollText, disabled: !r.deploymentId || !s.startedAt ? "It has not run yet" : false, onSelect: () => ops.showLogs(ui.projectId, r, s) },
    ...(r.traceId ? [{ kind: "item" as const, label: "Show trace", icon: Waypoints, onSelect: () => ops.showTrace(ui.projectId, r.traceId!) }] : []),
    sep,
    { kind: "item", label: "Copy result", icon: Copy, disabled: s.size ? false : "It has none", onSelect: () => ops.copyResult(ui.projectId, r.id, s.position) },
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => void ops.copy(s.name, "the name") },
  ];
}

const MANY: BulkAction[] = ["retry", "resume", "pause", "move", "cancel"];
const MANY_LABEL: Record<BulkAction, string> = { retry: "Retry", resume: "Continue", pause: "Pause", move: "Move to the current version", cancel: "Cancel" };

/** Several runs. */
export function bulkMenu(list: WorkflowRun[], ui: FlowUi, done: () => void): MenuEntry[] {
  return [
    { kind: "label", label: `${list.length} selected` },
    ...MANY.flatMap((a): MenuEntry[] => {
      const fit = fitting(list, a);
      const no = list.map((r) => ui.no(r.environmentId)).find(Boolean) || (!fit.length && "None of them is in a state for it");
      return [...(a === "cancel" ? [mentionItem(...list.map((r) => workflowMention(ui.projectId, r))), sep] : []), { kind: "item", label: `${MANY_LABEL[a]}${fit.length && fit.length < list.length ? ` ${fit.length}` : ""}…`, icon: LOOK[a][1], danger: a === "cancel", disabled: no, onSelect: () => void ops.actMany(ui.projectId, a, { ids: fit.map((r) => r.id) }).then((ok) => ok && done()) }];
    }),
  ];
}

/** Everything the filters show, whether it is loaded or not. */
export const allMenu = (query: RunQuery, tab: RunTab | undefined, ui: FlowUi, no: string | false): MenuEntry[] =>
  MANY.map((a) => ({ kind: "item", label: a === "retry" ? "Retry all failed…" : a === "move" ? "Move all to the current version…" : `${MANY_LABEL[a]} all…`, icon: LOOK[a][1], danger: a === "cancel", disabled: no || (!statusesFor(a, tab).length && "No run of this tab is in a state for it"), onSelect: () => void ops.actMany(ui.projectId, a, { query, tab }) }));

export function flowMenu(w: Workflow, ui: FlowUi): MenuEntry[] {
  const no = ui.no(w.environmentId);
  const at = { env: w.environmentId, service: w.serviceId, workflow: w.name };
  const query = { environment: w.environmentId, service: w.serviceId, workflow: w.name };
  return [
    { kind: "item", label: "Run…", icon: Play, disabled: no || (w.old && "The running version does not have it"), onSelect: () => ui.askStart(w) },
    { kind: "item", label: "Show runs", icon: ListFilter, shortcut: ["enter"], onSelect: () => ui.show(at) },
    { kind: "item", label: "Show failed runs", icon: ListFilter, disabled: !w.counts.failed && "None has failed", onSelect: () => ui.show({ ...at, status: "failed" }) },
    ...(w.limit || w.rate ? [{ kind: "item" as const, label: "Who waits…", icon: ListOrdered, onSelect: () => ui.show({ line: idOf(w) }) }] : []),
    { kind: "item", label: "Open in query", icon: ChartSpline, onSelect: () => ops.openQuery(ui.projectId, w) },
    ...(w.webhook ? [{ kind: "submenu" as const, label: "Webhook", icon: Webhook, items: hookMenu(w, ui) }] : []),
    ...w.queues.map((q): MenuEntry => ({ kind: "item", label: `Open queue ${q.name}`, icon: Inbox, disabled: !q.id && (q.problem ?? "It is not on the canvas"), onSelect: () => ops.openQueue(ui.projectId, w.environmentId, q.id!) })),
    ...w.events.map((e): MenuEntry => ({ kind: "item", label: `Send ${e}…`, icon: Send, disabled: no, onSelect: () => ui.askEvent(w.environmentId, e) })),
    sep,
    { kind: "item", label: "Retry all failed…", icon: RotateCcw, disabled: no || (!w.counts.failed && "None has failed"), onSelect: () => void ops.actMany(ui.projectId, "retry", { query }) },
    { kind: "item", label: "Cancel all…", icon: Ban, danger: true, disabled: no || (!(w.counts.running + w.counts.waiting + w.counts.paused + w.counts.stopped) && "None is in progress"), onSelect: () => void ops.actMany(ui.projectId, "cancel", { query }) },
    sep,
    mentionItem(workflowMention(ui.projectId, w)),
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => void ops.copy(w.name, "the name") },
    { kind: "submenu", label: w.serviceName, icon: Settings, items: appMenu(w, ui) },
  ];
}

/** The address with which a service outside starts a workflow. here: its last calls are shown already. */
export function hookMenu(w: Workflow, ui: FlowUi, here?: boolean): MenuEntry[] {
  const no = ui.no(w.environmentId);
  const none = w.webhook?.check === "open" && "Its code says that calls are not checked";
  return [
    { kind: "item", label: "Copy address", icon: Copy, disabled: no, onSelect: () => ops.copyHook(w) },
    ...(here ? [] : [{ kind: "item" as const, label: "Show the last calls", icon: ListFilter, disabled: no, onSelect: () => ui.show({ hook: idOf(w) }) }]),
    { kind: "item", label: "Send a test…", icon: Send, disabled: no, onSelect: () => ui.askTest(w) },
    sep,
    { kind: "item", label: "Copy secret", icon: KeyRound, disabled: no || none || (w.webhook?.noSecret && "It has none yet"), onSelect: () => ops.copyHookSecret(w) },
    { kind: "item", label: "New secret…", icon: KeyRound, disabled: no || none, onSelect: () => ui.askSecret(w) },
    { kind: "item", label: "New address…", icon: RefreshCw, danger: true, disabled: no, onSelect: () => void ops.newHookAddress(ui.projectId, w) },
  ];
}

/** How the address names a workflow. */
export const idOf = (w: Pick<Workflow, "serviceId" | "name">) => `${w.serviceId}/${w.name}`;

/** The runs of one value of a limit. */
export function lineMenu(w: Workflow, k: WorkflowLineKey, ui: FlowUi): MenuEntry[] {
  const no = ui.no(w.environmentId);
  const query = { environment: w.environmentId, service: w.serviceId, workflow: w.name, per: k.key || undefined };
  return [
    { kind: "item", label: "Show its runs", icon: ListFilter, shortcut: ["enter"], onSelect: () => ui.show({ env: w.environmentId, service: w.serviceId, workflow: w.name, per: query.per }) },
    ...k.runs.slice(0, 3).map((r): MenuEntry => ({ kind: "item", label: `Open ${shortId(r)}, which runs`, icon: PanelRightOpen, onSelect: () => ui.open(r) })),
    ...(k.key ? [sep, { kind: "item" as const, label: "Copy value", icon: Copy, onSelect: () => void ops.copy(k.key, "the value") }] : []),
    sep,
    { kind: "item", label: "Pause its runs…", icon: CirclePause, disabled: no, onSelect: () => void ops.actMany(ui.projectId, "pause", { query }) },
    { kind: "item", label: "Cancel its runs…", icon: Ban, danger: true, disabled: no, onSelect: () => void ops.actMany(ui.projectId, "cancel", { query }) },
  ];
}

/** A service with workflows. */
export const appMenu = (a: Pick<WorkflowApp, "serviceId" | "serviceName" | "environmentId">, ui: FlowUi): MenuEntry[] => [
  { kind: "item", label: "Open service", icon: PanelRightOpen, onSelect: () => ops.openService(ui.projectId, a.environmentId, a.serviceId, "deployments") },
  { kind: "item", label: "Ask it again", icon: RefreshCw, disabled: ui.no(a.environmentId), onSelect: () => void ops.refresh(ui.projectId, a) },
  sep,
  { kind: "item", label: "New token…", icon: KeyRound, danger: true, disabled: ui.noToken(a.environmentId), onSelect: () => ui.askRotate(a) },
];

/** What is about a whole environment. */
export const envMenu = (envId: string, paused: WorkflowPausedEnv | undefined, ui: FlowUi): MenuEntry[] => [
  { kind: "item", label: "Send an event…", icon: Send, disabled: ui.no(envId), onSelect: () => ui.askEvent(envId) },
  sep,
  paused
    ? { kind: "item", label: "Continue all workflows", icon: CirclePlay, disabled: ui.no(envId), onSelect: () => void ops.goOn(ui.projectId, paused, ui.envName(envId)) }
    : { kind: "item", label: "Pause all workflows…", icon: CirclePause, disabled: ui.no(envId), onSelect: () => void ops.hold(ui.projectId, envId, ui.envName(envId)) },
];

/** An older version that runs still need. */
export function versionMenu(v: WorkflowOldVersion, ui: FlowUi): MenuEntry[] {
  const query = { environment: v.environmentId, deployment: v.deploymentId };
  return [
    { kind: "item", label: "Show its runs", icon: ListFilter, onSelect: () => ui.show({ env: v.environmentId, deployment: v.deploymentId }) },
    { kind: "item", label: "Move them to the current version…", icon: ArrowRightToLine, disabled: ui.no(v.environmentId), onSelect: () => void ops.actMany(ui.projectId, "move", { query }) },
    { kind: "item", label: "Open deployment", icon: v.state === "gone" ? Clock : GalleryVerticalEnd, onSelect: () => ops.openVersion(ui.projectId, v) },
    sep,
    { kind: "item", label: "Cancel its runs…", icon: Ban, danger: true, disabled: ui.no(v.environmentId), onSelect: () => void ops.actMany(ui.projectId, "cancel", { query }) },
  ];
}
