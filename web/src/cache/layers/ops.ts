// What a person can do with layers. Everything that deletes asks the server
// first what would go, shows that, and asks.
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { copy, toastProblem } from "@/backups/ops";
import { bytes, duration } from "@/lib/format";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { layersApi } from "./api";
import { hoursText, staysText } from "./logic";
import { lk } from "./queries";
import type { KeepInput, Layer, LayerPreview, RulesChange, Selection, Stays } from "./types";

export { copy };

export const refreshLayers = () => queryClient.invalidateQueries({ queryKey: lk.all });

/** The page's content. What a person pressed may be gone afterwards (a deleted layer, a disabled button); the focus then goes here and not to the top of the page. */
export const VIEW = "cache-view";
export const keepFocus = () =>
  void setTimeout(() => {
    const at = document.activeElement;
    if (!at || at === document.body || at.matches(":disabled")) document.getElementById(VIEW)?.focus({ preventScroll: true });
  }, 50);

const layersWord = (n: number) => `${n} ${n === 1 ? "layer" : "layers"}`;

export const STAYS: Record<Stays["why"], string> = {
  busy: "a build uses them now",
  rule: "pinned, or a rule keeps them",
  below: "other layers stand on them",
  shared: "others use them, or may have",
  rights: "projects you may not deploy use them",
  outside: "this BuildKit is not Kild's",
};

export const slowerText = (p: LayerPreview) => p.slower.slice(0, 2).map((s) => `${s.service}: next build about +${duration(s.ms)}`);

/** Runs a preview after a yes. `title` names what goes. True when it ran. */
export async function runCleanup(p: LayerPreview, title: string, body?: string): Promise<boolean> {
  if (!p.token) {
    const why = p.stays[0];
    toast({ title: "Nothing to delete", description: why ? `${staysText(why.layers)}: ${STAYS[why.why]}.` : "No layer fits.", duration: 6000 });
    return false;
  }
  const ok = await confirm({
    title,
    body: [body, `${layersWord(p.layers)}, ${bytes(p.bytes)}.`, ...slowerText(p), p.confirm && "This is every layer there is: the next build of every service starts from nothing."].filter(Boolean).join("\n"),
    confirmLabel: `Delete ${bytes(p.bytes)}`,
    danger: true,
    typeToConfirm: p.confirm,
  });
  if (!ok) return false;
  try {
    const f = await layersApi.cleanup(p.token, p.confirm);
    const errs = f.errors ?? [];
    toast({
      title: `${bytes(f.freedBytes)} freed`,
      description: errs.length ? `${layersWord(f.deleted)} deleted. ${errs.join(" ")}` : `${layersWord(f.deleted)} deleted.${f.kept ? ` ${staysText(f.kept)}: a build used them meanwhile.` : ""}`,
      tone: errs.length ? "danger" : "success",
      duration: errs.length ? 10_000 : 4000,
    });
  } catch (err) {
    toastProblem(err, "Couldn't clean up");
  }
  void refreshLayers().then(keepFocus);
  return true;
}

export async function deleteLayer(l: Layer) {
  try {
    const p = await layersApi.preview({ layers: [{ cache: l.cache, id: l.id }] });
    await runCleanup(p, `Delete ${l.label}?`, p.layers > 1 ? "What stands on it goes too." : undefined);
  } catch (err) {
    toastProblem(err, `Couldn't delete ${l.label}`);
  }
}

export async function cleanUp(sel: Selection, title: string) {
  try {
    await runCleanup(await layersApi.preview(sel), title);
  } catch (err) {
    toastProblem(err, "Couldn't look at the layers");
  }
}

export async function keepStep(i: KeepInput, label: string) {
  try {
    await layersApi.keep(i);
    toast({ title: i.keep === "always" ? `Pinned ${label}` : i.keep === "hours" ? `${label} is kept ${hoursText(i.hours!)}` : `${label} follows the rules again`, tone: "success", duration: 2500 });
  } catch (err) {
    toastProblem(err, `Couldn't change how long ${label} is kept`);
  }
  await refreshLayers();
}

/** Pins a layer's step for the service that used it last, or takes the pin away from whoever set it. */
export const pinLayer = (l: Layer) => {
  const u = (l.pinned && l.pin) || l.users[0]!;
  return keepStep({ projectId: u.projectId, serviceId: u.serviceId, step: l.step, keep: l.pinned ? "default" : "always" }, l.label);
};

/** Saves rules; asks first when they delete something the next time they run. True once saved. */
export async function saveRules(change: RulesChange): Promise<boolean> {
  try {
    const e = await layersApi.previewRules(change);
    if (e.layers) {
      const ok = await confirm({
        title: `Save, and delete ${bytes(e.bytes)}?`,
        body: `${layersWord(e.layers)} ${e.layers === 1 ? "does not fit these rules and goes" : "do not fit these rules and go"} within minutes${e.confirm ? ". This is every layer there is: the next build of every service starts from nothing" : ""}.`,
        confirmLabel: "Save rules",
        danger: true,
        typeToConfirm: e.confirm,
      });
      if (!ok) return false;
    }
    queryClient.setQueryData(lk.rules(change.projectId ?? ""), await layersApi.saveRules({ ...change, confirm: e.confirm }));
    toast({ title: "Rules saved", tone: "success", duration: 2500 });
    void refreshLayers();
    keepFocus();
    return true;
  } catch (err) {
    toastProblem(err, "Couldn't save the rules");
    return false;
  }
}

export const openBuild = (projectId: string, envId: string, serviceId: string, deployment: string) => void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId, envId }, search: { sel: serviceId, tab: "deployments", dep: deployment } });
