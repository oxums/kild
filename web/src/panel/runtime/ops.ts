// Run now, Stop, Sleep now and Wake now: one behaviour for the canvas menu,
// the palette, the panel buttons and the cron tab. Each says what happened in
// a toast; failures carry the server's what/why/fix (errorText).
import { qk } from "@/api/queries";
import type { Deployment, EnvironmentView, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { canvasHandle } from "@/canvas/handle";
import { duration } from "@/lib/format";
import { cronKey } from "@/panel/cron/queries";
import { mergeRun } from "@/panel/cron/logic";
import { errorText } from "@/panel/ops";
import { getPanel } from "@/panel/panel-store";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { runtime, type CronRun, type CronView } from "./api";

const resource = (envId: string, id: string) => queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources.find((r) => r.id === id);
const nameOf = (envId: string, id: string) => resource(envId, id)?.name ?? "the service";

/** Patches the resource's status in the env view (the live events confirm or correct it). */
function patchStatus(envId: string, id: string, status: Partial<NonNullable<Resource["status"]>>) {
  queryClient.setQueryData<EnvironmentView>(qk.env(envId), (v) =>
    v ? { ...v, resources: v.resources.map((r) => (r.id === id && r.status ? { ...r, status: { ...r.status, ...status } } : r)) } : v,
  );
}

function putDeployment(d: Deployment) {
  queryClient.setQueryData<Deployment[]>(qk.deployments(d.resourceId), (l) => l?.map((x) => (x.id === d.id ? { ...x, ...d } : x)));
  patchStatus(d.environmentId, d.resourceId, { state: d.state, message: d.message, deploymentId: d.id });
}

/** Opens the service's Cron tab (canvas panel), selecting the service if it isn't open. */
export function openCronTab(id: string) {
  const p = getPanel();
  if (p?.resourceId === id) p.setTab("cron");
  else canvasHandle.get()?.openResource(id, "cron");
}

export async function runCronNow(envId: string, id: string): Promise<CronRun | null> {
  const name = nameOf(envId, id);
  try {
    const run = await runtime.runCron(id);
    queryClient.setQueryData<CronView>(cronKey(id), (v) => v && mergeRun(v, run));
    toast({
      title: `Started a run of ${name}`,
      description: "It runs outside the schedule; the history shows its output when it ends.",
      tone: "success",
      action: getPanel()?.resourceId === id ? undefined : { label: "View runs", onClick: () => openCronTab(id) },
    });
    return run;
  } catch (e) {
    toast({ title: `Couldn't run ${name}`, description: errorText(e), tone: "danger" });
    return null;
  }
}

export async function stopCronRun(envId: string, id: string, run: CronRun): Promise<void> {
  const name = nameOf(envId, id);
  const ok = await confirm({
    title: `Stop this run of ${name}?`,
    body: "It gets SIGTERM, then SIGKILL after the grace period (deploy.stop.grace). Work it hasn't saved is lost, and the run is recorded as failed.",
    confirmLabel: "Stop run",
    danger: true,
  });
  if (!ok) return;
  try {
    await runtime.stopCronRun(id, run.id);
    toast({ title: "Stopping the run", description: "The history updates when it has exited." });
  } catch (e) {
    toast({ title: "Couldn't stop the run", description: errorText(e), tone: "danger" });
  }
}

export async function sleepNow(envId: string, id: string): Promise<void> {
  const name = nameOf(envId, id);
  try {
    putDeployment(await runtime.sleep(id));
    toast({
      title: `${name} is asleep`,
      description: "Its next request or TCP connection wakes it, and waits while it starts.",
      action: { label: "Wake now", onClick: () => void wakeNow(envId, id) },
    });
  } catch (e) {
    toast({ title: `Couldn't put ${name} to sleep`, description: errorText(e), tone: "danger" });
  }
}

export async function wakeNow(envId: string, id: string): Promise<void> {
  const name = nameOf(envId, id);
  const before = resource(envId, id)?.status;
  // "Waking…" at once; the call answers only once it serves.
  patchStatus(envId, id, { message: "Waking up: you asked it to" });
  const t0 = Date.now();
  try {
    const d = await toast.promise(runtime.wake(id), {
      loading: `Waking ${name}…`,
      success: (woke) => ({ title: `${name} is awake`, description: woke.message || `Serving again after ${duration(Date.now() - t0)}.` }),
      error: (e) => ({ title: `Couldn't wake ${name}`, description: errorText(e) }),
    });
    putDeployment(d);
  } catch {
    if (before) patchStatus(envId, id, { message: before.message });
  }
}
