// Update operations shared by buttons, menus and palette actions. Applying
// a database or a new major version confirms with the risk spelled out;
// restoring data is typed-confirm (GitHub's repo-delete pattern); every
// failure is a what / why / fix toast.
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { copy, toastProblem } from "@/backups/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { updates } from "./api";
import { hasUpdate, riskyApply, showVersion } from "./logic";
import { putUpdate, uk } from "./queries";
import type { UpdateState } from "./types";

export { copy };

const refresh = () => queryClient.invalidateQueries({ queryKey: uk.all });
const v = showVersion;

export async function check(resourceId: string, name: string) {
  try {
    const u = await updates.check(resourceId);
    putUpdate(queryClient, u);
    if (u.status === "error") toast({ title: `Couldn't check ${name}`, description: u.error, tone: "danger", duration: 10_000 });
    else if (hasUpdate(u))
      toast({
        title: `${name}: ${v(u.latest)} is out`,
        description: u.status === "waiting" ? `Running ${v(u.current)}. ${u.waiting ?? "It waits for the maintenance window."}` : u.mode === "auto" ? `Running ${v(u.current)}; updating now.` : `Running ${v(u.current)}.`,
        tone: "success",
        action: u.mode === "auto" ? undefined : { label: "Update", onClick: () => void apply(u) },
      });
    else toast({ title: `${name} is up to date`, description: `Running ${v(u.current)}, the newest its ${u.track ?? "digest"} track allows.`, tone: "success", duration: 3000 });
  } catch (err) {
    toastProblem(err, `Couldn't check ${name} for an update`);
  }
}

export async function apply(u: UpdateState) {
  const risk = riskyApply(u);
  const saves = u.before && u.before !== "none" ? ` A ${u.before === "both" ? "snapshot and a backup are" : `${u.before} is`} taken first.` : "";
  const ok = await confirm({
    title: `Update ${u.name} to ${v(u.latest)}?`,
    body: `${risk ? `${risk} ` : ""}Kild ${u.changesetId ? "applies the staged changeset, " : ""}deploys ${v(u.latest)} and watches it through the soak time; if it crashes it ${u.history ? "rolls back" : "can be rolled back"}.${saves}`,
    confirmLabel: "Update",
    danger: !!risk,
  });
  if (!ok) return;
  try {
    putUpdate(queryClient, await updates.apply(u.resourceId, true));
    toast({ title: `Updating ${u.name}`, description: `${v(u.current)} → ${v(u.latest)}. Follow it here or in the Deployments tab.`, tone: "success" });
  } catch (err) {
    toastProblem(err, `Couldn't update ${u.name}`);
  }
  void refresh();
}

export async function skip(u: Pick<UpdateState, "resourceId" | "name" | "latest">, version = u.latest) {
  const ok = await confirm({ title: `Skip ${v(version)}?`, body: `${u.name} won't update to this version automatically; a staged changeset for it is discarded. A newer version is offered again, and Update still works by hand.`, confirmLabel: "Skip" });
  if (!ok) return;
  try {
    putUpdate(queryClient, await updates.skip(u.resourceId, version));
  } catch (err) {
    toastProblem(err, `Couldn't skip ${u.name}'s update`);
  }
}

export async function unskip(u: Pick<UpdateState, "resourceId" | "name">, version: string) {
  try {
    putUpdate(queryClient, await updates.unskip(u.resourceId, version));
    toast({ title: `${v(version)} is offered again`, description: `The next check of ${u.name} considers it.`, tone: "success", duration: 3000 });
  } catch (err) {
    toastProblem(err, `Couldn't take ${v(version)} off ${u.name}'s skip list`);
  }
}

export async function restore(u: UpdateState) {
  const saved = u.saved ?? [];
  const ok = await confirm({
    title: `Restore ${u.name}'s data from before the update?`,
    body: `${saved.map((s) => `${s.kind} ${s.name || s.id}`).join(", ")}. Backups restore through the backup pipeline (it backs up today's data first, then waits for you to swap); snapshots become new volumes staged in your draft. Data written since the update is replaced once you swap or deploy.`,
    confirmLabel: "Restore",
    danger: true,
    typeToConfirm: u.name,
  });
  if (!ok) return;
  try {
    putUpdate(queryClient, await updates.restore(u.resourceId));
    toast({ title: `Restoring ${u.name}`, description: "Swap restored backups in from the Backups tab; deploy staged volumes from Review.", tone: "success", duration: 8000 });
  } catch (err) {
    toastProblem(err, `Couldn't restore ${u.name}'s data`);
  }
  void refresh();
}

/** Opens the service on its canvas, Settings › Updates. */
export function openSettings(u: Pick<UpdateState, "projectId" | "environmentId" | "resourceId">) {
  void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: u.projectId, envId: u.environmentId }, search: { sel: u.resourceId, tab: "settings" } });
}

export function openChangelog(url: string) {
  window.open(url, "_blank", "noopener,noreferrer");
}
