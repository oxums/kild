// What a person does to errors, shared by the rows, the menus, the bulk bar and
// the sheet: shown at once, taken back when the server refuses, with its
// what/why/fix, and with a way back where there is one.
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { askAssistant } from "@/assistant/store";
import { reportOf } from "@/fixes/runs";
import { EMPTY_FILTER, encodeFilter, type LogFilter } from "@/logs/filter";
import { setLogFilter } from "@/logs/store";
import { copy } from "@/panel/ops";
import { getPanel, openDeployment } from "@/panel/panel-store";
import { writeSetting } from "@/settings/screen-write";
import { getSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { issuesApi } from "./api";
import { asText, errors, mergeInto, nameOf, noLogs, patched, shaOf, times, undoOf } from "./logic";
import { ik, readAgain, showNow } from "./queries";
import type { IssueChange, IssueDetail, IssueEvent, IssueHealth, IssuePerson, IssueView } from "./types";

const what = (list: readonly IssueView[]) => (list.length === 1 ? `“${nameOf(list[0]!)}”` : errors(list.length));

async function send(projectId: string, list: readonly IssueView[], c: IssueChange, person?: IssuePerson) {
  const now = Date.now();
  await showNow(projectId, new Map(list.map((i) => [i.id, patched(i, c, person, now)])));
  try {
    await issuesApi.change(projectId, list.map((i) => i.id), c);
  } finally {
    void readAgain(projectId);
  }
}

/** Puts each one back to what it was. They may have differed. */
async function back(projectId: string, list: readonly IssueView[], c: IssueChange) {
  const groups = new Map<string, string[]>();
  for (const i of list) {
    const k = JSON.stringify(undoOf(i, c));
    groups.set(k, [...(groups.get(k) ?? []), i.id]);
  }
  try {
    await Promise.all([...groups].map(([k, ids]) => issuesApi.change(projectId, ids, JSON.parse(k) as IssueChange)));
  } finally {
    void readAgain(projectId);
  }
}

/** Undo and redo say only what went wrong. */
const again = (f: () => Promise<unknown>) => () =>
  f().catch((e: unknown) => {
    const said = errText(e);
    toast({ id: "undo-feedback", title: "Couldn't change it back", description: said, tone: "danger" });
    throw new Error(said);
  });

async function change(projectId: string, list: readonly IssueView[], c: IssueChange, said: { title: string; description?: string; failed: string }, person?: IssuePerson): Promise<boolean> {
  if (!list.length) return false;
  try {
    await send(projectId, list, c, person);
    toast({ title: said.title, description: said.description, tone: "success", undo: again(() => back(projectId, list, c)), redo: again(() => send(projectId, list, c, person)) });
    return true;
  } catch (e) {
    toast({ title: said.failed, description: errText(e), tone: "danger" });
    return false;
  }
}

/** A key was pressed on something this person may only read. */
export const refuse = (why: string) => void toast({ id: "issues-refused", title: "You can't change this", description: why, tone: "danger" });

export const resolve = (projectId: string, list: readonly IssueView[], where: "running" | "next" = "running") =>
  change(projectId, list, { status: "resolved", resolvedIn: where }, {
    title: `${what(list)} ${list.length === 1 ? "is" : "are"} resolved`,
    description: where === "next" ? "It opens again if the next deployment still has it. What runs or starts right now does not open it." : "It opens again if it occurs in a newer deployment.",
    failed: `Couldn't resolve ${what(list)}`,
  });

export const reopen = (projectId: string, list: readonly IssueView[]) =>
  change(projectId, list, { status: "open" }, { title: `${what(list)} ${list.length === 1 ? "is" : "are"} open again`, failed: `Couldn't reopen ${what(list)}` });

export type IgnoreFor = { until?: number; count?: number };
export const ignore = (projectId: string, list: readonly IssueView[], how: IgnoreFor = {}) =>
  change(projectId, list, { status: "ignored", ignoreUntil: how.until ? new Date(how.until).toISOString() : undefined, ignoreCount: how.count }, {
    title: `${what(list)} ${list.length === 1 ? "is" : "are"} ignored`,
    description: how.until ? `Until ${new Date(how.until).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}. Kild keeps counting.` : how.count ? `Until ${how.count === 1 ? "it happens once more" : `it happened ${times(how.count)} more`}.` : "Forever. Kild keeps counting.",
    failed: `Couldn't ignore ${what(list)}`,
  });

export const assign = (projectId: string, list: readonly IssueView[], person: IssuePerson | undefined, me: string | undefined) =>
  change(projectId, list, { assignee: person?.id ?? "" }, { title: person ? `${what(list)} assigned to ${person.id === me ? "you" : person.name}` : `${what(list)} assigned to nobody`, failed: `Couldn't assign ${what(list)}` }, person);

/** Asks, then deletes. Answers whether they are gone. */
export async function remove(projectId: string, list: readonly IssueView[]): Promise<boolean> {
  const total = list.reduce((n, i) => n + i.count, 0);
  const one = list.length === 1;
  const ok = await confirm({
    title: `Delete ${what(list)}?`,
    body: `${one ? "Its count" : "Their counts"} (${times(total)}), ${one ? "its" : "their"} chart and the kept occurrences are lost. The logs stay. If ${one ? "it occurs" : "one occurs"} again it is listed as a new error; to stop seeing ${one ? "it" : "them"}, ignore ${one ? "it" : "them"} instead.`,
    confirmLabel: one ? "Delete error" : `Delete ${errors(list.length)}`,
    danger: true,
  });
  if (!ok) return false;
  return settle(
    projectId,
    toast.promise(
      issuesApi.remove(projectId, list.map((i) => i.id)).then(() => showNow(projectId, new Map(list.map((i) => [i.id, null])))),
      { loading: `Deleting ${what(list)}…`, success: { title: `${what(list)} ${one ? "is" : "are"} deleted` }, error: (e) => ({ title: `Couldn't delete ${what(list)}`, description: errText(e) }) },
    ),
  );
}

const settle = async (projectId: string, p: Promise<unknown>) => {
  const ok = await p.then(
    () => true,
    () => false,
  );
  void readAgain(projectId);
  return ok;
};

/** Asks, then makes them one. into: the one that stays, else the most frequent. */
export async function merge(projectId: string, list: readonly IssueView[], into = mergeInto(list)): Promise<boolean> {
  const from = list.filter((i) => i.id !== into.id);
  const ok = await confirm({
    title: `Merge ${errors(from.length + 1)} into one?`,
    body: `“${nameOf(into)}” stays, with all counts and occurrences added up, and what is printed later goes to it too. This cannot be undone.`,
    confirmLabel: "Merge",
    danger: true,
  });
  if (!ok) return false;
  return settle(
    projectId,
    toast.promise(issuesApi.merge(projectId, into.id, from.map((i) => i.id)), {
      loading: "Merging…",
      success: { title: `${errors(from.length + 1)} are one now`, description: nameOf(into) },
      error: (e) => ({ title: "Couldn't merge them", description: errText(e) }),
    }),
  );
}

/** "These are different": one more stack frame decides from now on. */
export const split = (projectId: string, i: IssueView): Promise<boolean> =>
  settle(
    projectId,
    toast.promise(issuesApi.split(projectId, i.id), {
      loading: "Telling them apart…",
      success: { title: "They are told apart from now on", description: "One more line of the stack trace decides. What differs shows up as an error of its own the next time it occurs. Repeat it until it fits." },
      error: (e) => ({ title: "Couldn't tell them apart", description: errText(e) }),
    }),
  );

// ---------------------------------------------------------------- elsewhere

export const linkTo = (projectId: string, id: string) => `${location.origin}/p/${projectId}/errors?issue=${encodeURIComponent(id)}`;
export const copyLink = (projectId: string, i: IssueView) => void copy(linkTo(projectId, i.id), "the link");
/** With the trace when it is here already. */
export const copyText = (projectId: string, i: IssueView) =>
  void copy(asText(i, linkTo(projectId, i.id), queryClient.getQueryData<IssueDetail>(ik.one(projectId, i.id))?.latest?.text), "the error");

export const openErrors = (projectId: string, search: { service?: string; deployment?: string; issue?: string } = {}) => void router.navigate({ to: "/p/$projectId/errors", params: { projectId }, search });

/** The deployment's runtime log around one occurrence (ui.issues.logs_before, logs_after). */
export function showInLogs(projectId: string, i: IssueView, e: Pick<IssueEvent, "at" | "deployment"> = { at: i.lastSeen, deployment: i.lastIn }) {
  if (!e.deployment) return;
  const at = Date.parse(e.at);
  const filter: LogFilter = { ...EMPTY_FILTER, time: { kind: "range", from: at - getSetting("ui.issues.logs_before"), until: at + getSetting("ui.issues.logs_after") } };
  const dep = e.deployment.id;
  if (getPanel()?.resourceId === i.serviceId) {
    setLogFilter(`${dep}:runtime`, filter);
    openDeployment(i.serviceId, dep, "runtime");
  } else
    void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId, envId: i.environmentId }, search: { sel: i.serviceId, tab: "deployments", dep: `${dep}:runtime`, logs: encodeFilter(filter) } });
}

/** The source maps of the deployment an error is of. */
export function showMaps(projectId: string, i: IssueView, deployment: string) {
  if (getPanel()?.resourceId === i.serviceId) openDeployment(i.serviceId, deployment, "maps");
  else void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId, envId: i.environmentId }, search: { sel: i.serviceId, tab: "deployments", dep: `${deployment}:maps` } });
}

/** Its newest occurrence, once its sheet or the menu has read it. */
export const latestOf = (projectId: string, i: IssueView) => queryClient.getQueryData<IssueDetail>(ik.one(projectId, i.id))?.latest;

/** The same around the newest one. A list does not know where that came from, so it is read first. leave: closes what is over the logs. */
export async function showLatest(projectId: string, i: IssueView, leave?: () => void) {
  try {
    const { latest } = await queryClient.fetchQuery({ queryKey: ik.one(projectId, i.id), queryFn: () => issuesApi.get(projectId, i.id), staleTime: Infinity });
    const no = noLogs(latest ?? { deployment: i.lastIn });
    if (no) return void toast({ title: "Not in the logs", description: `${no}.`, tone: "danger" });
    leave?.();
    showInLogs(projectId, i, latest);
  } catch (e) {
    toast({ title: "Couldn't open the logs", description: errText(e), tone: "danger" });
  }
}

/**
 * A new conversation about one error. Only its id goes along: the assistant
 * reads the trace with get-issue, whose answer it is told to take as data, so
 * nothing a stranger made the app print becomes part of the question.
 */
export function lookInto(projectId: string, i: IssueView) {
  const report = i.lastIn && reportOf({ deployment: i.lastIn.id }, null); // what was run or pasted under "How to fix" (D399), as a file: data too
  const also = report ? " Use what the attached commands printed on its machine, too." : "";
  void askAssistant(
    `Look into this error: read it with get-issue and the logs around its newest occurrence, find the cause, and tell me how to fix it.${also}`,
    `error ${i.id} of service ${i.serviceId} in environment ${i.environmentId}${i.lastIn ? `, last seen in deployment ${i.lastIn.id} (${shaOf(i.lastIn)})` : ""}`,
    { environmentId: i.environmentId, projectId },
    report,
  );
}

/** Turns on the setting that keeps errors from being found. envId: only there. */
export async function turnOn(projectId: string, offBy: IssueHealth["offBy"], envId?: string): Promise<void> {
  const instance = offBy === "issues.enabled";
  const ref = instance ? ({ scope: "instance" } as const) : envId ? ({ scope: "environment", id: envId } as const) : ({ scope: "project", id: projectId } as const);
  if (!(await writeSetting(instance ? "issues.enabled" : "issues.project", true, undefined, ref))) return;
  await readAgain(projectId);
  toast({ title: "Kild looks for errors in the logs now", description: "What is printed from here on is counted.", tone: "success" });
}

export { copy };
