// The menu of an error, the same in its row, its "…" button and the bulk bar:
// the fastest first, what deletes last. What cannot be done now stays in place
// with the reason, so nothing jumps.
import { Check, ClipboardCopy, EyeOff, Link2, Merge, PanelRightOpen, RotateCcw, ScrollText, Split, Trash2, UserRound, UserRoundCheck } from "lucide-react";
import { AgentIcon } from "@/assistant/AgentIcon";
import { errorMention, mentionItem } from "@/assistant/mention-menu";
import type { silencePresets } from "@/monitors/queries";
import { numList } from "@/traces/settings";
import type { MenuEntry } from "@/ui/menu-types";
import { MAX_COUNT, noEdit, noLogs, noMerge } from "./logic";
import * as ops from "./ops";
import type { IssuePerson, IssueView } from "./types";

/** What only a screen can do, and who is there. */
export interface IssueUi {
  projectId: string;
  /** The list's keys work here, so the entries show them. */
  keys: boolean;
  me: IssuePerson | undefined;
  people: IssuePerson[];
  /** How long an error can be ignored with one click. */
  waits: ReturnType<typeof silencePresets>;
  /** For how many more times: ui.issues.ignore_counts. */
  counts: number[];
  /** Asks how long or how often. */
  askIgnore(list: IssueView[]): void;
  /** Asks which other ones. */
  askMerge(i: IssueView): void;
}

const sep: MenuEntry = { kind: "separator" };
const key = (ui: IssueUi, k: string) => (ui.keys ? [k] : undefined);
export const countsOf = (setting: string) => numList(setting).filter((n) => Number.isInteger(n) && n > 0 && n <= MAX_COUNT);

export const resolveEntries = (list: IssueView[], ui: IssueUi): MenuEntry[] => [
  { kind: "item", label: "In the running deployment", icon: Check, shortcut: key(ui, "e"), onSelect: () => void ops.resolve(ui.projectId, list) },
  { kind: "item", label: "In the next one", icon: Check, onSelect: () => void ops.resolve(ui.projectId, list, "next") },
];

export const ignoreEntries = (list: IssueView[], ui: IssueUi): MenuEntry[] => [
  { kind: "item", label: "Forever", icon: EyeOff, shortcut: key(ui, "i"), onSelect: () => void ops.ignore(ui.projectId, list) },
  sep,
  ...ui.waits.map((p): MenuEntry => ({ kind: "item", label: `For ${p.label}`, onSelect: () => void ops.ignore(ui.projectId, list, { until: Date.now() + p.seconds * 1000 }) })),
  sep,
  ...ui.counts.map((n): MenuEntry => ({ kind: "item", label: `Until ${n.toLocaleString("en-US")} more`, onSelect: () => void ops.ignore(ui.projectId, list, { count: n }) })),
  { kind: "item", label: "Choose…", onSelect: () => ui.askIgnore(list) },
];

export function assignEntries(list: IssueView[], ui: IssueUi): MenuEntry[] {
  const is = (id: string) => list.every((i) => (i.assignee?.id ?? "") === id);
  const to = (p: IssuePerson | undefined) => () => void ops.assign(ui.projectId, list, p, ui.me?.id);
  return [
    ...(ui.me ? [{ kind: "item" as const, label: "Me", icon: UserRoundCheck, shortcut: key(ui, "a"), checked: is(ui.me.id), onSelect: to(ui.me) }] : []),
    ...ui.people.filter((p) => p.id !== ui.me?.id).map((p): MenuEntry => ({ kind: "item", label: p.name, icon: UserRound, checked: is(p.id), onSelect: to(p) })),
    sep,
    { kind: "item", label: "Nobody", checked: is(""), onSelect: to(undefined) },
  ];
}

/** One error. open: absent in its own sheet. gone: closes its sheet. */
export function issueMenu(i: IssueView, ui: IssueUi, open?: () => void, gone?: () => void): MenuEntry[] {
  const list = [i];
  const no = noEdit(list);
  const mine = !!ui.me && i.assignee?.id === ui.me.id;
  const other = i.other && "These are many different errors";
  return [
    ...(open ? [{ kind: "item" as const, label: "Open", icon: PanelRightOpen, shortcut: ["enter"], onSelect: open }, sep] : []),
    i.status === "resolved" ? { kind: "item", label: "Reopen", icon: RotateCcw, shortcut: key(ui, "e"), disabled: no, onSelect: () => void ops.reopen(ui.projectId, list) } : { kind: "submenu", label: "Resolve", icon: Check, disabled: no, items: resolveEntries(list, ui) },
    i.status === "ignored" ? { kind: "item", label: "Stop ignoring", icon: RotateCcw, shortcut: key(ui, "i"), disabled: no, onSelect: () => void ops.reopen(ui.projectId, list) } : { kind: "submenu", label: "Ignore", icon: EyeOff, disabled: no, items: ignoreEntries(list, ui) },
    { kind: "item", label: mine ? "Assigned to you" : "Assign to me", icon: UserRoundCheck, shortcut: key(ui, "a"), checked: mine, disabled: no, onSelect: () => void ops.assign(ui.projectId, list, mine ? undefined : ui.me, ui.me?.id) },
    { kind: "submenu", label: "Assign", icon: UserRound, disabled: no, items: assignEntries(list, ui) },
    sep,
    { kind: "item", label: "Show in logs", icon: ScrollText, disabled: noLogs(ops.latestOf(ui.projectId, i) ?? { deployment: i.lastIn, stream: i.kind && "sdk" }), onSelect: () => void ops.showLatest(ui.projectId, i, gone) },
    { kind: "item", label: "Look into it", icon: AgentIcon, onSelect: () => ops.lookInto(ui.projectId, i) },
    mentionItem(errorMention(ui.projectId, i)),
    { kind: "item", label: "Copy link", icon: Link2, onSelect: () => ops.copyLink(ui.projectId, i) },
    { kind: "item", label: "Copy as text", icon: ClipboardCopy, onSelect: () => ops.copyText(ui.projectId, i) },
    sep,
    { kind: "item", label: "These are different", icon: Split, disabled: other || no, onSelect: () => void ops.split(ui.projectId, i) },
    { kind: "item", label: "Merge…", icon: Merge, disabled: other || no, onSelect: () => ui.askMerge(i) },
    sep,
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: no, onSelect: () => void ops.remove(ui.projectId, list).then((ok) => ok && gone?.()) },
  ];
}

/** Several of them. */
export function bulkMenu(list: IssueView[], ui: IssueUi, done: () => void): MenuEntry[] {
  const no = noEdit(list);
  const over = list.every((i) => i.status !== "open");
  return [
    { kind: "label", label: `${list.length} selected` },
    over ? { kind: "item", label: "Reopen", icon: RotateCcw, disabled: no, onSelect: () => void ops.reopen(ui.projectId, list) } : { kind: "submenu", label: "Resolve", icon: Check, disabled: no, items: resolveEntries(list, ui) },
    { kind: "submenu", label: "Ignore", icon: EyeOff, disabled: no, items: ignoreEntries(list, ui) },
    { kind: "submenu", label: "Assign", icon: UserRound, disabled: no, items: assignEntries(list, ui) },
    mentionItem(...list.map((i) => errorMention(ui.projectId, i))),
    { kind: "item", label: "Merge…", icon: Merge, disabled: noMerge(list), onSelect: () => void ops.merge(ui.projectId, list).then((ok) => ok && done()) },
    sep,
    { kind: "item", label: `Delete ${list.length}…`, icon: Trash2, danger: true, disabled: no, onSelect: () => void ops.remove(ui.projectId, list).then((ok) => ok && done()) },
  ];
}
