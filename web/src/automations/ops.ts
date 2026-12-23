// What a person does to an automation, shared by the rows, the menus, the
// detail and the editor: each confirms what is dangerous, shows the change at
// once where it can, takes it back when the server refuses, and says why with
// the server's what/why/fix.
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { copy } from "@/panel/ops";
import { writeSetting } from "@/settings/screen-write";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { automationsApi, type Automation, type AutomationInput, type AutomationRun, type AutomationSaved, type AutomationTrigger } from "./api";
import { copyName, heldRuns, linkKind, undoOf, why } from "./logic";
import { ak, cached, dropAutomation, putAutomation, putRun, startedRun } from "./queries";
import { secretsHere, showChange } from "./store";

export { copy };

const swallow = () => {};

export const openAutomation = (projectId: string, search: { automation?: string; run?: string }) => void router.navigate({ to: "/p/$projectId/automations", params: { projectId }, search });

/** Opens a run wherever it belongs: the run before one in a chain is another automation's. */
export async function openRun(id: string): Promise<void> {
  try {
    const r = await automationsApi.getRun(id);
    openAutomation(r.projectId, { automation: r.automationId, run: r.id });
  } catch (e) {
    toast({ title: "Couldn't open that run", description: why(e), tone: "danger" });
  }
}

/** Takes in a saved automation, and shows the secrets of the addresses this made. */
function took(s: AutomationSaved, show: ReturnType<typeof secretsHere>): Automation {
  putAutomation(s.automation);
  if (s.secrets.length) show({ name: s.automation.name, why: "created", secrets: s.secrets });
  return s.automation;
}

export async function create(projectId: string, body: AutomationInput): Promise<Automation> {
  const show = secretsHere();
  return took(await automationsApi.create(projectId, body), show);
}

/** The last change of each automation: the next one starts after its answer, and builds on it. */
const turns = new Map<string, Promise<unknown>>();
/** "<id> <version>" → the version this person's own change made of it. What they opened before it still holds. */
const mine = new Map<string, number>();
/** Tests only. */
export function resetChanges() {
  turns.clear();
  mine.clear();
}

/**
 * Sends a change, shown at once and gone again when it is refused. seen: the
 * version the person had in front of them when they began, so what someone else
 * changed since is refused (412) and never written over; without it the newest.
 */
export function save(a: Automation, p: AutomationInput, seen?: number): Promise<Automation> {
  const hide = showChange(a.id, p);
  const show = secretsHere();
  const turn = (turns.get(a.id) ?? Promise.resolve()).then(async () => {
    try {
      let version = seen ?? cached(a.projectId)?.find((x) => x.id === a.id)?.version ?? a.version;
      for (let next; (next = mine.get(`${a.id} ${version}`)); ) version = next;
      const s = await automationsApi.update({ id: a.id, version }, p);
      mine.set(`${a.id} ${version}`, s.automation.version);
      return took(s, show);
    } finally {
      hide();
    }
  });
  turns.set(
    a.id,
    turn.catch((e) => {
      const read = queryClient.invalidateQueries({ queryKey: ak.list(a.projectId) });
      return e instanceof ApiError ? read : undefined; // no answer at all: reading again may take until the network is back
    }),
  );
  return turn;
}

/** Undo and redo: without a toast of their own, which would be one more thing to undo. A refusal is said, and keeps the entry. */
const again = (name: string, f: () => Promise<unknown>) => () =>
  f().catch((e: unknown) => {
    const said = why(e);
    toast({ id: "undo-feedback", title: `Couldn't change “${name}”`, description: said, tone: "danger" });
    throw new Error(said);
  });

export async function setEnabled(a: Automation, enabled: boolean): Promise<void> {
  try {
    await save(a, { enabled });
    toast({
      title: enabled ? `“${a.name}” is on` : `“${a.name}” is off`,
      description: enabled ? "It runs as you, with your permissions." : a.activeRun ? `The run that is going goes on${a.waitingRun ? ", the one that waited is cancelled" : ""}. Stop it from its run.` : undefined,
      tone: "success",
      undo: again(a.name, () => save(a, { enabled: !enabled })),
      redo: again(a.name, () => save(a, { enabled })),
    });
  } catch (e) {
    toast({ title: enabled ? `Couldn't turn on “${a.name}”` : `Couldn't turn off “${a.name}”`, description: why(e), tone: "danger" });
  }
}

/** An edit in place: shown at once, with a way back. seen: the version when the person began. */
export async function edit(a: Automation, p: AutomationInput, seen?: number): Promise<void> {
  if (!Object.keys(p).length) return;
  const back = undoOf(a, p);
  try {
    const next = await save(a, p, seen);
    toast({
      title: `“${next.name}” changed`,
      description: a.enabled && next.runAs !== a.runAs ? "It runs as you from now on, because you decided what it does." : undefined,
      tone: "success",
      undo: again(next.name, () => save(next, back, next.version)),
      redo: again(next.name, () => save(next, p, next.version)),
    });
  } catch (e) {
    toast({ title: `Couldn't change “${a.name}”`, description: why(e), tone: "danger" });
  }
}

/** Runs it once, on the newest event that matches. Answers the run, or undefined when it could not start. watch: offer to open it; without, the caller does. */
export async function runNow(a: Automation, watch = true): Promise<AutomationRun | undefined> {
  if (!watch) {
    // The run on screen says it all; a toast would lie on its buttons.
    try {
      const r = await automationsApi.run(a.id);
      startedRun(r);
      return r;
    } catch (e) {
      toast({ title: `Couldn't run “${a.name}”`, description: why(e), tone: "danger" });
      return undefined;
    }
  }
  const onEvents = a.triggers.some((t) => t.type === "event");
  return toast
    .promise(automationsApi.run(a.id), {
      loading: `Starting “${a.name}”…`,
      success: (r) => {
        startedRun(r);
        return {
          title: r.state === "waiting" ? `“${a.name}” runs next` : `“${a.name}” runs now`,
          description:
            r.state === "waiting" ? "One run goes at a time: it starts when the one before it is done." : r.cause.event ? `On the newest event that matches: ${r.cause.title || r.cause.event}` : onEvents ? "No recent event matches, so it runs without one." : undefined,
          action: { label: "Watch", onClick: () => openAutomation(a.projectId, { automation: a.id, run: r.id }) },
        };
      },
      error: (e) => ({ title: `Couldn't run “${a.name}”`, description: why(e) }),
    })
    .catch(() => undefined);
}

export async function duplicate(a: Automation): Promise<void> {
  const name = copyName(a.name, (cached(a.projectId) ?? [a]).map((x) => x.name));
  const { environmentId, prompt, workspace, budgetUsd } = a;
  // Without ids: they are triggers of their own, and an incoming one gets its own address.
  const triggers = a.triggers.map(({ id: _id, path: _path, ...t }) => t);
  await toast
    .promise(create(a.projectId, { name, environmentId, prompt, workspace, budgetUsd, triggers, enabled: false }), {
      loading: `Copying “${a.name}”…`,
      success: (made) => ({ title: `“${name}” is there, and off`, description: "Change what should differ, then turn it on.", action: { label: "Open", onClick: () => openAutomation(a.projectId, { automation: made.id }) } }),
      error: (e) => ({ title: `Couldn't copy “${a.name}”`, description: why(e) }),
    })
    .catch(swallow);
}

/** Asks for the name, then deletes it with its runs. Answers whether it is gone. */
export async function remove(a: Automation): Promise<boolean> {
  const ok = await confirm({
    title: `Delete “${a.name}”?`,
    // A held run is not the active one.
    body: `Its runs and their costs go with it${a.activeRun ? ", and the run that is going stops" : ""}.${heldRuns(a) ? " The change that waits for you is thrown away." : ""} Pull requests it opened stay open.`,
    confirmLabel: "Delete automation",
    danger: true,
    typeToConfirm: a.name,
  });
  if (!ok) return false;
  try {
    await toast.promise(automationsApi.remove(a.id, a.name), {
      loading: `Deleting “${a.name}”…`,
      success: () => (dropAutomation(a.projectId, a.id), { title: `“${a.name}” is deleted` }),
      error: (e) => ({ title: `Couldn't delete “${a.name}”`, description: why(e) }),
    });
    return true;
  } catch {
    void queryClient.invalidateQueries({ queryKey: ak.list(a.projectId) });
    return false;
  }
}

/** Stops the agent, or takes a run that waits off the queue. A held change is dropped where its files are shown. */
export async function cancelRun(r: AutomationRun): Promise<void> {
  if (r.state === "running" && !(await confirm({ title: "Stop this run?", body: "The agent stops at once and no pull request opens. What it cost so far counts.", confirmLabel: "Stop run", danger: true }))) return;
  await toast
    .promise(automationsApi.cancel(r.id), {
      loading: "Stopping the run…",
      success: (x) => (putRun(x), { title: r.state === "waiting" ? "The run is off the queue" : "The run is stopped" }),
      error: (e) => ({ title: "Couldn't stop the run", description: why(e) }),
    })
    .catch(swallow);
}

/** Shows an address's secret, or with rotate asks and makes a new one. */
export async function secret(a: Automation, t: AutomationTrigger, rotate: boolean): Promise<void> {
  if (rotate) {
    const ok = await confirm({ title: "Replace the secret?", body: "The old one stops working at once: whoever calls this address is refused until they use the new one.", confirmLabel: "Replace secret", danger: true });
    if (!ok) return;
  }
  const show = secretsHere();
  try {
    const s = await automationsApi.secret(a.id, t.id!, rotate);
    if (!show({ name: a.name, why: rotate ? "replaced" : "shown", secrets: [s] }) && rotate) toast({ title: `The secret of “${a.name}” is replaced`, description: "Open the automation and choose Show secret to see the new one.", tone: "success" });
  } catch (e) {
    toast({ title: rotate ? "Couldn't replace the secret" : "Couldn't show the secret", description: why(e), tone: "danger" });
  }
}

/** The project's switch (automations.enabled), on for this project. */
export async function turnOnHere(projectId: string): Promise<void> {
  if (!(await writeSetting("automations.enabled", true, undefined, { scope: "project", id: projectId }))) return;
  await queryClient.invalidateQueries({ queryKey: ["automations", projectId, "options"] });
  toast({ title: "Automations are on for this project", description: "Each one still has a switch of its own.", tone: "success" });
}

/** What started a run: a page here, or a web page in a new tab. Nothing else is followed: the link comes from outside. */
export function openLink(link: string) {
  if (linkKind(link) === "app") router.history.push(link);
  else if (linkKind(link) === "web") window.open(link, "_blank", "noopener,noreferrer");
}
