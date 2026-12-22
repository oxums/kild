// What an admin does to a node, shared by the context menu, the detail sheet
// and the page: each confirms what is dangerous by naming what stops, puts the
// answer into the cache, and explains failures with the server's what/why/fix.
import { createElement } from "react";
import { ApiError } from "@/api/api";
import { projectsQuery } from "@/api/queries";
import { getAppContext } from "@/app/context";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { copy } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { nodesApi, type JoinToken, type Node, type NodeList, type Work } from "./api";
import { cannotRemove, drainPlan, removePlan } from "./logic";
import { PlanBody } from "./PlanBody";
import { dropNode, nk, putNode } from "./queries";

export { copy };

const swallow = () => {};
/** Runs an action whose answer is the node: a toast for how it went, the answer into the cache. */
const act = (p: Promise<Node>, loading: string, success: string, error: string, description?: string) =>
  toast.promise(p, { loading, success: (n) => (putNode(n), { title: success, description }), error });

export const setCordon = (n: Node, on: boolean) =>
  act(
    nodesApi.cordon(n.id, on),
    on ? `Closing ${n.name} for new work…` : `Opening ${n.name} for new work…`,
    on ? `${n.name} gets no new work` : `${n.name} takes new work again`,
    on ? `Couldn't close ${n.name} for new work` : `Couldn't open ${n.name} for new work`,
    on ? "What runs there stays. Allow new work again from the same menu." : undefined,
  ).catch(swallow);

/** force: also pause what is in use. */
export async function drainNode(n: Node, force = false) {
  const plan = drainPlan(n, force);
  if (!(await confirm({ title: plan.title, body: createElement(PlanBody, { plan }), confirmLabel: plan.confirmLabel, danger: force }))) return;
  await act(nodesApi.drain(n.id, force ? "force" : "start"), force ? `Pausing the rest on ${n.name}…` : `Moving work away from ${n.name}…`, `${n.name} is draining`, `Couldn't drain ${n.name}`).catch(swallow);
}

export const cancelDrain = (n: Node) =>
  act(nodesApi.drain(n.id, "cancel"), "Cancelling the drain…", `The drain of ${n.name} is cancelled`, "Couldn't cancel the drain", "What it paused stays paused until someone uses it.").catch(swallow);

/** Runs its checks; answers whether it can take work. */
export async function checkNode(n: Pick<Node, "id" | "name">): Promise<boolean> {
  try {
    const next = await nodesApi.check(n.id);
    putNode(next);
    return next.checks.every((c) => c.ok);
  } catch (e) {
    const p = e as { message?: string; detail?: string };
    toast({ title: `Couldn't check ${n.name}`, description: [p.message, p.detail].filter(Boolean).join(". "), tone: "danger" });
    return false;
  }
}
/** The same from a menu, where a toast says how it went. */
export const checkFromMenu = (n: Node) =>
  toast
    .promise(nodesApi.check(n.id), {
      loading: `Checking ${n.name}…`,
      success: (x) => {
        putNode(x);
        const bad = x.checks.filter((c) => !c.ok);
        return bad.length
          ? { title: `${n.name} needs ${bad.length === 1 ? "a fix" : `${bad.length} fixes`}`, description: `${bad[0]!.name}: ${bad[0]!.fix ?? bad[0]!.detail ?? ""}`, tone: "danger", action: { label: "Show", onClick: () => openNode(n.id) } }
          : { title: `${n.name} has everything it needs` };
      },
      error: `Couldn't check ${n.name}`,
    })
    .catch(swallow);

export const updateNode = (n: Node, version: string) =>
  act(nodesApi.update(n.id), `Updating ${n.name}…`, `${n.name} is updating to ${version}`, `Couldn't update ${n.name}`, "Its sandboxes keep running while its agent restarts.").catch(swallow);

/**
 * Asks, removes, and shows what may be left on the machine until dismissed.
 * leave: without stopping its work. Answers whether it is gone.
 */
export async function removeNode(was: Node, leave = false): Promise<boolean> {
  // The menu or toast this comes from may be older than the list. From here on the plan is fixed: what is shown is what is sent.
  const n = queryClient.getQueryData<NodeList>(nk.list)?.nodes.find((x) => x.id === was.id) ?? was;
  const blocked = cannotRemove(n);
  if (blocked) {
    toast({ title: `${n.name} cannot be removed right now`, description: `${blocked}.`, tone: "info" });
    return false;
  }
  const plan = removePlan(n, Date.now(), leave);
  const ok = await confirm({ title: plan.title, body: createElement(PlanBody, { plan }), confirmLabel: plan.confirmLabel, danger: true, typeToConfirm: plan.typed ? n.name : undefined });
  if (!ok) return false;
  try {
    await toast.promise(nodesApi.remove(n.id, n.name, plan.work), {
      loading: `Removing ${n.name}…`,
      success: (left) => {
        dropNode(n.id);
        const cmd = /sudo kild agent leave/.exec(left)?.[0];
        return left
          ? { title: `${n.name} is removed, its machine is not cleaned up`, description: left, tone: "info", duration: Infinity, action: cmd ? { label: "Copy command", onClick: () => void copy(cmd, "the command") } : undefined }
          : { title: `${n.name} is removed` };
      },
      // An offer, not the next dialog: with ui.danger.skip_confirm on, that one would answer itself.
      error: (e) => ({
        title: `Couldn't remove ${n.name}`,
        ...(e instanceof ApiError && e.code === "node_work_stays" && { duration: Infinity, action: { label: "Remove anyway…", onClick: () => void removeNode(n, true) } }),
      }),
    });
    return true;
  } catch {
    void queryClient.invalidateQueries({ queryKey: nk.all }); // it may be closed for new work now, or not connected any more
    return false;
  }
}

export async function revokeCommand(t: JoinToken) {
  const ok = await confirm({ title: "Revoke this command?", body: "It stops working at once. A machine it is running on right now is refused.", confirmLabel: "Revoke", danger: true });
  if (!ok) return;
  await toast
    .promise(nodesApi.revoke(t.id), { loading: "Revoking the command…", success: "The command no longer works", error: "Couldn't revoke the command" })
    .catch(swallow);
  void queryClient.invalidateQueries({ queryKey: nk.all });
}

// ---------------------------------------------------------------- ways out

export const openNode = (id: string) => void router.navigate({ to: "/settings/nodes", search: { node: id } });

/** Opens a piece of work where it lives. A sandbox's environment is asked for on click: the nodes list does not carry it. */
export async function openWork(w: Work) {
  if (w.kind === "dev box" && w.projectId) return void router.navigate({ to: "/p/$projectId/devboxes", params: { projectId: w.projectId }, search: { box: w.id } });
  try {
    const at = await nodesApi.sandboxHome(w.id);
    void router.navigate({ to: "/p/$projectId/e/$envId/sandboxes", params: { projectId: at.projectId, envId: at.environmentId }, search: { sb: w.id } });
  } catch (e) {
    const p = e as { message?: string; detail?: string };
    toast({ title: `Couldn't open ${w.name}`, description: [p.message, p.detail].filter(Boolean).join(". "), tone: "danger" });
  }
}
/** A snapshot has no page, and nobody can ask which environment it is in. */
export const canOpen = (w: Work) => w.kind !== "snapshot";

/** New sandbox with this machine picked, in the environment last looked at, else the first one. */
export async function newSandboxOn(id: string) {
  const envs = (await queryClient.ensureQueryData(projectsQuery)).environments;
  const env = envs.find((e) => e.id === getAppContext().envId) ?? envs[0];
  if (!env) return void toast({ title: "No environment yet", description: "Sandboxes live in a project's environment. Make a project first, then pick this node in New sandbox.", tone: "info" });
  void router.navigate({ to: "/p/$projectId/e/$envId/sandboxes", params: { projectId: env.projectId, envId: env.id }, search: { new: true, node: id } });
}
