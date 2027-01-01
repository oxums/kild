// The build cache of one service (D481, D482): the question before a failed
// build is made again, clearing, and sharing again. The plan of a clear is its
// confirmation: what goes, what stays for others, and what gets slower.
import { createElement } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { Deployment, EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { toastProblem } from "@/backups/ops";
import { elsewhere, outOfMemory } from "@/buildlimits/logic";
import { bytes } from "@/lib/format";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { ClearPlan } from "./ClearPlan";
import { layersApi } from "./layers/api";
import { refreshLayers } from "./layers/ops";
import { lk } from "./layers/queries";

/** Whether Kild builds this service, so that leaving out the cache can mean something. Of static sites those from a repository. */
export const builds = (r?: { kind: string; source?: { repo?: string; image?: string }; config?: Record<string, unknown> }) =>
  !!r && (r.kind === "static" ? !!r.source?.repo : (r.kind === "service" || r.kind === "cron") && !(r.source?.image && !r.source.repo) && !elsewhere(r.config?.builder));

export const serviceCache = (id: string) => queryClient.fetchQuery({ queryKey: lk.service(id), queryFn: () => layersApi.service(id), staleTime: 5000 });

/** The builder failed (core/deploy/build.go), and not for want of memory: no cache explains what comes before it, a limit, or a start that failed. */
const buildFailed = (d: Deployment) => d.state === "failed" && !!d.message?.startsWith("Build failed: ") && !outOfMemory(d.message);

/** What the log of a build said that an old cache explains (core/fixes/stale.go), "" when nothing. */
export const staleWhy = (message?: string) => /An old build cache can cause this: ([^\n.]+)/.exec(message ?? "")?.[1] ?? "";

const list = (xs: string[]) => (xs.length > 1 ? `${xs.slice(0, -1).join(", ")} and ${xs.at(-1)}` : (xs[0] ?? ""));

/**
 * Before these are deployed again: which of them without what is in the build
 * cache. Asks only when a build failed that used it. null: not at all.
 * `of`: the deployment it was asked for, else each one's last counts.
 */
export async function askCache(envId: string, ids: string[], of?: Deployment): Promise<string[] | null> {
  const all = queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources ?? [];
  const failed = (
    await Promise.all(
      ids.map(async (id) => {
        const r = all.find((x) => x.id === id);
        const st = r?.status;
        const last = st?.lastDeployFailed ? st.failedDeploymentId : st?.state === "failed" ? st.deploymentId : undefined;
        if (!builds(r) || !(of ?? last)) return [];
        const d = of ?? (await queryClient.fetchQuery({ queryKey: qk.deployments(id), queryFn: () => api.deployments(id) })).find((x) => x.id === last);
        if (!d || !buildFailed(d)) return [];
        const c = await serviceCache(id);
        // Without a cache already, or the failed build was the first one after a clear: it used nothing old.
        return c.noBuild || !c.on || (c.own && !c.own.built) ? [] : [{ id, name: r!.name, why: staleWhy(d.message) }];
      }),
    ).catch(() => []) // deploying again must not fail because of a question
  ).flat();
  if (!failed.length) return [];
  const stale = failed.find((f) => f.why);
  const names = failed.slice(0, 3).map((f) => f.name);
  if (failed.length > 3) names.push(`${failed.length - 3} more`);
  let without = !!stale;
  const again = { label: "Redeploy", pick: () => (without = false) };
  const fresh = { label: "Without the cache", pick: () => (without = true) };
  const ok = await confirm({
    title: ids.length > 1 ? `Redeploy ${ids.length} services?` : `Redeploy ${names[0]}?`,
    body: `${of ? "This" : "The last"} build${failed.length > 1 ? "s" : ""}${ids.length > 1 ? ` of ${list(names)}` : ""} failed${stale ? `: ${stale.why}. Something old in the build cache can cause this` : ""}.`,
    confirmLabel: (stale ? fresh : again).label,
    second: stale ? again : fresh,
  });
  return ok ? (without ? failed.map((f) => f.id) : []) : null;
}

const word = (n: number, one: string) => `${n} ${one}${n === 1 ? "" : "s"}`;

/** Clears the build cache of a service, after showing what that does. True once cleared. */
export async function clearServiceCache(id: string, name: string): Promise<boolean> {
  try {
    const p = await layersApi.previewClear(id);
    const freed = p.layers.bytes + p.savedBytes;
    const ok = await confirm({ title: `Clear the build cache of ${name}?`, body: createElement(ClearPlan, { p, id, name }), confirmLabel: freed ? `Clear ${bytes(freed)}` : "Clear", danger: true, approve: true });
    if (!ok) return false;
    const c = await layersApi.clear(id, p.layers.token!);
    toast({
      title: `Build cache of ${name} cleared`,
      description: [c.freedBytes ? `${bytes(c.freedBytes)} freed${c.layers ? `, ${word(c.layers, "layer")} deleted` : ""}.` : "", "Its next build starts from nothing.", ...c.problems].filter(Boolean).join(" "),
      tone: c.problems.length ? "info" : "success",
      duration: c.problems.length ? 10_000 : 4000,
    });
    return true;
  } catch (err) {
    toastProblem(err, `Couldn't clear the build cache of ${name}`);
    return false;
  } finally {
    void refreshLayers();
    void queryClient.invalidateQueries({ queryKey: ["cache"] });
  }
}

/** True once it shares. */
export async function shareServiceCache(id: string, name: string): Promise<boolean> {
  try {
    await layersApi.share(id);
    toast({ title: `${name} shares the build cache again`, tone: "success", duration: 2500 });
    return true;
  } catch (err) {
    toastProblem(err, `Couldn't have ${name} share the build cache`);
    return false;
  } finally {
    void refreshLayers();
  }
}
