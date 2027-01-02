// What a person does to workflows, shared by the rows, the menus, the bulk bar,
// the palette and the run's sheet.
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { askAssistant } from "@/assistant/store";
import { quoteValue } from "@/explorer/lang";
import { jsonText } from "@/forms/json";
import { EMPTY_FILTER, encodeFilter, type LogFilter } from "@/logs/filter";
import { setLogFilter } from "@/logs/store";
import { copy, stage } from "@/panel/ops";
import { copyText } from "@/panel/CopyButton";
import { getPanel, openDeployment } from "@/panel/panel-store";
import { writeSetting } from "@/settings/screen-write";
import { getSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { confirm, type ConfirmOptions } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { workflowsApi, type BulkInput, type RunQuery } from "./api";
import { isUndoing, nameOf, oneLine, runs, statusesFor, undoable, type RunTab } from "./logic";
import { readAgain, take, wk } from "./queries";
import type { BulkAction, RunAction, Workflow, WorkflowApp, WorkflowOldVersion, WorkflowPausedEnv, WorkflowRun, WorkflowRunView, WorkflowsChanged, WorkflowStep } from "./types";

const list = (names: readonly string[], max = 8) => names.slice(0, max).map((n) => oneLine(n, 40)).join(", ") + (names.length > max ? ` and ${names.length - max} more` : "");

/** The run with its steps, as it is now: what a question says must not come from an older look at it. */
const whole = (projectId: string, id: string) => queryClient.fetchQuery({ queryKey: wk.one(projectId, id), queryFn: () => workflowsApi.run(projectId, id), staleTime: 0 });

const PAST: Record<RunAction, string> = { cancel: "is cancelled", pause: "is paused", resume: "goes on", retry: "is tried again", move: "goes on in the current version", rerun: "runs again" };
const VERB: Record<RunAction, string> = { cancel: "cancel", pause: "pause", resume: "continue", retry: "retry", move: "move", rerun: "run" };

/** What has to be known before a yes, or nothing when it can simply be done. */
async function question(projectId: string, r: WorkflowRun, a: RunAction, step?: WorkflowStep, undo?: () => void): Promise<ConfirmOptions | null> {
  if (a === "cancel") {
    const v = await whole(projectId, r.id);
    const left = undoable(v);
    if (isUndoing(v)) return { title: `Stop undoing ${nameOf(r)}?`, body: `It ends now, and the rest stays as it is.${left.length ? ` Not undone: ${list(left)}.` : ""}`, confirmLabel: "Stop undoing", danger: true };
    return {
      title: `Cancel ${nameOf(r)}?`,
      body: `It does not go on, and cannot be continued. A step that runs now still finishes. Runs it started keep going.${left.length ? `\n\nThese steps can be undone first: ${list(left)}.` : ""}${v.lost ? "\n\nAn answer of the app got lost, so it may have done one more step. Undo asks it first." : ""}`,
      confirmLabel: "Cancel run",
      danger: true,
      second: (left.length || v.lost) && undo ? { label: "Undo, then cancel", pick: undo } : undefined,
    };
  }
  if (a === "rerun")
    return {
      title: step ? `Run ${nameOf(r)} again from “${oneLine(step.name, 40)}”?` : `Run ${nameOf(r)} again?`,
      body: step
        ? `A new run takes over the results of the steps before it. This one and what follows happen once more, with everything they do outside: mails, payments, entries.`
        : "A new run starts with the same input. Everything its steps do outside happens once more: mails, payments, entries.",
      confirmLabel: "Run again",
    };
  if (a === "move") {
    const done = (await whole(projectId, r.id)).timeline.filter((s) => s.state === "done").map((s) => s.name);
    return {
      title: `Move ${nameOf(r)} to the current version?`,
      body: `${done.length ? `Already done, and not repeated: ${list(done)}. ` : ""}The current code is asked first. If it has other steps, the run stops again before any of them starts.`,
      confirmLabel: "Move",
    };
  }
  if (a === "retry" && r.status === "failed") {
    const { repeats } = await whole(projectId, r.id);
    if (repeats.length) return { title: `Retry ${nameOf(r)}?`, body: `These finished steps run once more, because the code asked for them after it had seen the failure: ${list(repeats)}.`, confirmLabel: "Retry" };
  }
  return null;
}

/** Does one thing with one run. Answers with the run (with rerun the new one), or null when it was not done. */
export async function act(projectId: string, r: WorkflowRun, a: RunAction, step?: WorkflowStep): Promise<WorkflowRunView | null> {
  const name = nameOf(r);
  let undo = false;
  try {
    const q = await question(projectId, r, a, step, () => (undo = true));
    if (q && !(await confirm(q))) return null;
    const v = await workflowsApi.act(projectId, r.id, a, step?.position, undo);
    take(projectId, v);
    const back = a === "pause" ? "resume" : a === "resume" && r.status === "paused" ? "pause" : null;
    const again = (x: RunAction) => () =>
      workflowsApi
        .act(projectId, r.id, x)
        .then((u) => take(projectId, u))
        .catch((e: unknown) => {
          toast({ id: "undo-feedback", title: "Couldn't change it back", description: errText(e), tone: "danger" });
          throw e;
        })
        .finally(() => void readAgain(projectId));
    const ended = a === "cancel" && (v.undo === "partly" || v.status === "failed");
    toast({ title: ended ? `Undoing ${name} ended` : `${name} ${isUndoing(v) && a === "cancel" ? "is being undone, then it is cancelled" : PAST[a]}`, tone: "success", ...(back && { undo: again(back), redo: again(a) }) });
    return v;
  } catch (e) {
    toast({ title: `Couldn't ${VERB[a]} ${name}`, description: errText(e), tone: "danger" });
    return null;
  } finally {
    void readAgain(projectId);
  }
}

const MANY: Record<BulkAction, { ask: string; body: string; done: string; danger?: boolean }> = {
  cancel: { ask: "Cancel", body: "They do not go on, and cannot be continued. Steps that run now still finish.", done: "cancelled", danger: true },
  pause: { ask: "Pause", body: "They wait until somebody continues them. Steps that run now still finish.", done: "paused" },
  resume: { ask: "Continue", body: "They go on where they are.", done: "continued" },
  retry: { ask: "Retry", body: "Each goes on at the step that failed. What finished before it is not repeated.", done: "tried again" },
  move: { ask: "Move", body: "They go on in the current version, and what is done stays done. Where the code has other steps now, the run stops again before any of them starts.", done: "moved" },
};

/** The most the API takes by name at once (ids of bulkWorkflowRuns). */
const MAX_IDS = 500;

/** Counts, asks with the count, then does it. ids: only these; else all that fit q. */
export async function actMany(projectId: string, a: BulkAction, what: { ids: string[] } | { query: RunQuery; tab?: RunTab }): Promise<boolean> {
  const parts: BulkInput[] = "ids" in what ? Array.from({ length: Math.ceil(what.ids.length / MAX_IDS) }, (_, k) => ({ action: a, ids: what.ids.slice(k * MAX_IDS, (k + 1) * MAX_IDS) })) : [{ ...what.query, action: a, status: statusesFor(a, what.tab) }];
  const sum = async (f: (input: BulkInput) => Promise<WorkflowsChanged>) => {
    const all = { count: 0, changed: 0, undo: 0, undoing: 0 };
    for (const p of parts) {
      const x = await f(p);
      all.count += x.count;
      all.changed += x.changed;
      all.undo += x.undo ?? 0;
      all.undoing += x.undoing ?? 0;
    }
    return all;
  };
  const m = MANY[a];
  try {
    const { count, undo: can, undoing } = await sum((p) => workflowsApi.count(projectId, p));
    if (!count) {
      toast({ title: `Nothing to ${VERB[a]}`, description: "No run here is in a state for it.", tone: "info" });
      return false;
    }
    let undo = false;
    const second = can ? { label: "Undo, then cancel", pick: () => void (undo = true) } : undefined;
    if (!(await confirm({ title: `${m.ask} ${runs(count)}?`, body: [m.body, can && `${runs(can)} ${can === 1 ? "has" : "have"} steps that can be undone first.`, undoing && `${runs(undoing)} ${undoing === 1 ? "is" : "are"} being undone already. That ${can ? "goes on with Undo, then cancel. Else it " : ""}ends where it is.`].filter(Boolean).join("\n\n"), confirmLabel: `${m.ask} ${runs(count)}`, danger: m.danger, second }))) return false;
    const { changed, count: fit } = await sum((p) => workflowsApi.bulk(projectId, undo ? { ...p, undo } : p));
    toast({
      title: `${runs(changed)} ${m.done}${undo ? ", once their steps are undone" : ""}`,
      description: changed < fit ? a === "move" ? `${runs(fit - changed)} were left: workflows.bulk.max is the most at once. Under Older versions, move those of each version.` : `${runs(fit - changed)} more fit. Do it again for the next ones: workflows.bulk.max is the most at once.` : undefined,
      tone: changed ? "success" : "info",
    });
    return true;
  } catch (e) {
    toast({ title: `Couldn't ${VERB[a]} the runs`, description: errText(e), tone: "danger" });
    return false;
  } finally {
    void readAgain(projectId);
  }
}

// ---------------------------------------------------------------- environments and services

export async function hold(projectId: string, envId: string, name: string) {
  const ok = await confirm({ title: `Pause all workflows of ${name}?`, body: "No step starts and schedules start nothing until you continue them. New runs wait. Steps that run now still finish.", confirmLabel: "Pause all" });
  if (!ok) return;
  await settle(projectId, workflowsApi.hold(envId), { title: `The workflows of ${name} are paused` }, `Couldn't pause the workflows of ${name}`);
}

export async function goOn(projectId: string, p: WorkflowPausedEnv, name: string) {
  const ok =
    !p.byKild ||
    (await confirm({
      title: `Continue the workflows of ${name}?`,
      body: `Kild holds them itself and lets them go on when it is done: ${oneLine(p.reason, 200)}. Only continue them if that work broke off, or they may work with data that is being replaced.`,
      confirmLabel: "Continue anyway",
      danger: true,
    }));
  if (ok) await settle(projectId, workflowsApi.goOn(p.environmentId, p.byKild), { title: `The workflows of ${name} go on` }, `Couldn't continue the workflows of ${name}`);
}

export const refresh = (projectId: string, a: Pick<WorkflowApp, "serviceId" | "serviceName">) =>
  settle(projectId, workflowsApi.refresh(a.serviceId), { title: `${a.serviceName} was asked for its workflows` }, `Couldn't ask ${a.serviceName}`);

async function settle(projectId: string, p: Promise<unknown>, done: { title: string; description?: string }, failed: string): Promise<boolean> {
  try {
    await p;
    toast({ ...done, tone: "success" });
    return true;
  } catch (e) {
    toast({ title: failed, description: errText(e), tone: "danger" });
    return false;
  } finally {
    void readAgain(projectId);
  }
}

/** Turns Workflows on for a service: a change that waits for the deployment, as in its settings. */
export async function turnOnFor(projectId: string, envId: string, id: string) {
  const r = queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources.find((x) => x.id === id);
  if (!r || !(await stage(envId, id, { config: { ...r.config, workflows: true } }, "Workflows"))) return;
  toast({ title: `Workflows is on for ${r.name}`, description: "Deploy it to begin.", tone: "success" });
  void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId, envId }, search: { sel: id, tab: "settings" } });
}

/** The switch of the whole server. */
export async function turnOnHere(projectId: string) {
  if (!(await writeSetting("workflows.enabled", true, undefined, { scope: "instance" }))) return;
  await readAgain(projectId);
  toast({ title: "Workflows are on", tone: "success" });
}

export const openVersion = (projectId: string, v: WorkflowOldVersion) => openDep(projectId, v.environmentId, v.serviceId, v.deploymentId);
export function openDep(projectId: string, envId: string, service: string, deployment: string) {
  if (getPanel()?.resourceId === service) openDeployment(service, deployment);
  else void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId, envId }, search: { sel: service, tab: "deployments", dep: deployment } });
}
export const openService = (projectId: string, envId: string, service: string, tab = "settings") => void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId, envId }, search: { sel: service, tab } });

// ---------------------------------------------------------------- elsewhere

export const linkTo = (projectId: string, run: string) => `${location.origin}/p/${projectId}/workflows?run=${encodeURIComponent(run)}`;
export const copyLink = (projectId: string, r: WorkflowRun) => void copy(linkTo(projectId, r.id), "the link");
export const copyId = (r: WorkflowRun) => void copy(r.id, "the id");
/** Whole, also when it was too large to come with the run. */
export const inputText = async (projectId: string, id: string) => (await lastInput(projectId, id)).text;
/** mask: what stands in it in place of secrets. With that it starts nothing. */
export const lastInput = async (projectId: string, id: string) => {
  const s = await workflowsApi.step(projectId, id, 0);
  return { text: jsonText(s.input ?? null), mask: s.mask };
};
/** Copies what is only read now. */
async function copyRead(get: () => Promise<string>, what: string) {
  if (await copyText(get, what)) toast({ title: `Copied ${what}`, tone: "success", duration: 1600 });
}
export const copyInput = (projectId: string, r: WorkflowRun) => void copyRead(() => inputText(projectId, r.id), "the input");
export const stepResult = async (projectId: string, run: string, position: number) => jsonText((await workflowsApi.step(projectId, run, position)).result ?? null);
export const copyResult = (projectId: string, run: string, position: number) => void copyRead(() => stepResult(projectId, run, position), "the result");
export { copy };

// ---------------------------------------------------------------- webhooks

/** The overview has the address already, so the browser allows the copy. */
export const copyHook = (w: Workflow) => void copyRead(async () => w.webhook?.address ?? (await workflowsApi.hook(w.serviceId, w.name)).address, "the address");
export const hookSecret = async (w: Pick<Workflow, "serviceId" | "name">) => (await workflowsApi.hookSecret(w.serviceId, w.name)).secret;
export const copyHookSecret = (w: Workflow) => void copyRead(() => hookSecret(w), "the secret");
export async function newHookAddress(projectId: string, w: Workflow) {
  const ok = await confirm({ title: `New address for ${w.name}?`, body: "Calls to the one it has now are refused at once, until the sender has the new one.", confirmLabel: "New address", danger: true });
  if (ok) await settle(projectId, workflowsApi.newHookAddress(w.serviceId, w.name), { title: `${w.name} has a new address`, description: "Put it in at the sender." }, "Couldn't change the address");
}
export const openQueue = (projectId: string, envId: string, id: string) => openService(projectId, envId, id, "messages");

/** The log of its deployment while the run, or one of its steps, worked. */
export function showLogs(projectId: string, r: WorkflowRun, s?: WorkflowStep) {
  if (!r.deploymentId) return;
  const around = getSetting("ui.workflows.logs_around");
  const from = Date.parse(s?.startedAt ?? s?.askedAt ?? r.startedAt ?? r.createdAt);
  const last = s?.tries.at(-1);
  // A step that is not over: to the end of its last try, or to now while it works.
  const until = s && !s.endedAt && !s.busy && last ? Date.parse(last.at) + last.ms : Date.parse((s ? s.endedAt : r.endedAt) ?? new Date().toISOString());
  const filter: LogFilter = { ...EMPTY_FILTER, time: { kind: "range", from: from - around, until: Math.max(from, until) + around } };
  if (getPanel()?.resourceId === r.serviceId) {
    setLogFilter(`${r.deploymentId}:runtime`, filter);
    openDeployment(r.serviceId, r.deploymentId, "runtime");
  } else void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId, envId: r.environmentId }, search: { sel: r.serviceId, tab: "deployments", dep: `${r.deploymentId}:runtime`, logs: encodeFilter(filter) } });
}
/** A run of a list does not say whether it has a trace. */
export async function showRunTrace(projectId: string, r: WorkflowRun) {
  try {
    const { traceId } = await whole(projectId, r.id);
    if (traceId) showTrace(projectId, traceId);
    else toast({ title: `${nameOf(r)} has no trace`, description: "Traces of workflows are off here, or this run was left out: workflows.traces and workflows.traces.sample.", tone: "info" });
  } catch (e) {
    toast({ title: `Couldn't open the trace of ${nameOf(r)}`, description: errText(e), tone: "danger" });
  }
}
/** How the runs of a workflow ended and how long they took, in the explorer. */
export const openQuery = (projectId: string, w: Pick<Workflow, "name" | "serviceName" | "environmentId">) => {
  const of = `{service=${quoteValue(w.serviceName)} workflow=${quoteValue(w.name)}}`;
  void router.navigate({ to: "/p/$projectId/e/$envId/metrics", params: { projectId, envId: w.environmentId }, search: { q: `succeeded_workflows${of} as "Succeeded" & failed_workflows${of} as "Failed" ;\nworkflow_duration${of} | p95 as "p95 duration"`, range: "24h" } });
};
export const showTrace = (projectId: string, traceId: string) => void router.navigate({ to: "/p/$projectId/traces/$traceId", params: { projectId, traceId } });

/** Only the run's id goes along: what the app wrote into it is read with the tools, as data. */
export const lookInto = (projectId: string, r: WorkflowRun) =>
  void askAssistant(
    "Look into this workflow run: read it with get-workflow-run and the logs of its service around that time, find out why it is where it is, and tell me what to do.",
    `workflow run ${r.id} (${r.status}) of service ${r.serviceId} in environment ${r.environmentId}`,
    { environmentId: r.environmentId, projectId },
  );
