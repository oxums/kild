// What a person does with a GPU, and its context menu: the same entries as its
// "more" button. Taking one out of use is a setting of the container backends
// of its machine (gpuExclude), so it goes through their settings.
import { Activity, Ban, Copy, ExternalLink, SlidersHorizontal, Undo2 } from "lucide-react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { ComponentInstance } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import { SERVER } from "@/nodes/api";
import * as nodes from "@/nodes/ops";
import { errorText } from "@/panel/ops";
import { writeSetting } from "@/settings/screen-write";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import type { GpuMachine, GpuUse, GpuView } from "./api";
import { lookOf } from "./logic";
import { readGpus } from "./queries";

type Service = Required<Pick<GpuUse, "projectId" | "environmentId" | "resourceId">>;
const serviceOf = (u: GpuUse | undefined): Service | undefined => (u?.projectId && u.environmentId && u.resourceId ? (u as Service) : undefined);

/** A tab of a service's panel; field: the setting to light up in it. */
export const openTab = (s: Service, tab: string, field?: string) =>
  void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: s.projectId, envId: s.environmentId }, search: { sel: s.resourceId, tab }, hash: field });

/** The container backends of a machine that give GPUs: each has a list of its own of what nobody gets. */
const backendsOf = async (node: string) => (await api.components()).filter((c) => (c.node ?? SERVER) === node && c.config.gpu === true && !!c.configSchema.properties?.gpuExclude);
const excluded = (c: ComponentInstance) => (Array.isArray(c.config.gpuExclude) ? (c.config.gpuExclude as string[]) : []);
/** "GPU-…" of "nvidia.com/gpu=GPU-…": a person may have written either. */
const bare = (id: string) => id.slice(id.indexOf("=") + 1);

async function setOut(m: GpuMachine, g: GpuView, out: boolean) {
  const list = await backendsOf(m.node);
  if (!list.length) throw new Error(`No container backend of ${m.name} gives GPUs any more. Turn on "Give GPUs to services" in its settings`);
  for (const c of list) {
    const was = excluded(c);
    const rest = was.filter((x) => bare(x) !== bare(g.id));
    if (!out && rest.length === was.length) throw new Error(`The settings of ${c.name} name it in another way: by its place in the machine, or with the whole card it is a part of. Change "GPUs taken out of use" there`);
    await api.configureComponent(c.id, { ...c.config, gpuExclude: out ? [...rest, g.id] : rest });
  }
  await Promise.all([queryClient.invalidateQueries({ queryKey: qk.components }), readGpus()]);
}

async function take(m: GpuMachine, g: GpuView, out: boolean) {
  const title = out ? `Couldn't take ${g.model} out of use` : `Couldn't let services use ${g.model} again`;
  try {
    await setOut(m, g, out);
    toast({ title: out ? `${g.model} is out of use` : `${g.model} can be used again`, tone: "success", undo: () => take(m, g, !out), redo: () => take(m, g, out) });
  } catch (e) {
    void readGpus();
    toast({ title, description: errorText(e), tone: "danger", action: { label: "Open components", onClick: () => void router.navigate({ to: "/components" }) } });
  }
}

export async function takeOut(m: GpuMachine, g: GpuView) {
  const ok = await confirm({
    title: `Take ${g.model} out of use?`,
    body: `No service gets this GPU of ${m.name} any more.${g.use ? ` ${g.use.name} keeps it until it starts again, and then waits if there is no other one.` : ""}`,
    confirmLabel: "Take out of use",
    danger: true,
  });
  if (ok) await take(m, g, true);
}

export function gpuMenu(m: GpuMachine, g: GpuView, admin: boolean): MenuEntry[] {
  const s = serviceOf(g.use);
  const why = s ? false : g.use ? "Not a service" : lookOf(g) === "free" ? "Nobody has it" : "Nobody you can see has it";
  const only = admin ? false : "Only instance admins can do this";
  return [
    { kind: "item", label: "Show service", icon: ExternalLink, disabled: why, onSelect: () => s && nodes.openService(s) },
    { kind: "item", label: "Open its metrics", icon: Activity, disabled: why, onSelect: () => s && openTab(s, "metrics") },
    { kind: "item", label: "Change its GPU…", icon: SlidersHorizontal, disabled: why, onSelect: () => s && openTab(s, "settings", "gpu") },
    ...(s ? [mentionItem(resourceMention(s.environmentId, s.resourceId, g.use!.name))] : []),
    { kind: "separator" },
    { kind: "item", label: "Copy ID", icon: Copy, onSelect: () => void nodes.copy(g.id, "the ID") },
    { kind: "separator" },
    g.takenOut
      ? { kind: "item", label: "Use it again", icon: Undo2, disabled: only, onSelect: () => void take(m, g, false) }
      : { kind: "item", label: "Take out of use…", icon: Ban, danger: true, disabled: only, onSelect: () => void takeOut(m, g) },
  ];
}

/** An admin lets one project use GPUs, where somebody just wanted one. */
export async function allowIn(projectId: string, name: string): Promise<void> {
  const ok = await confirm({
    title: `Allow GPUs in ${name}?`,
    body: "The GPU's driver runs in the machine's own kernel, and that is what keeps services apart. A mistake in it can give a service with a GPU the whole machine. Allow it only for a project whose code you trust.",
    confirmLabel: "Allow",
    danger: true,
  });
  if (ok && (await writeSetting("gpu.allowed", true, undefined, { scope: "project", id: projectId }, true))) await readGpus();
}

/** The settings of a machine's container backend, at its switch for GPUs. */
export async function openBackend(m: GpuMachine): Promise<void> {
  try {
    const all = (await api.components()).filter((c) => (c.node ?? SERVER) === m.node && !!c.configSchema.properties?.gpu);
    const c = all.find((x) => x.isDefault) ?? all[0];
    if (!c) throw new Error(`${m.name} has no container backend that can give GPUs. Docker and Podman cannot yet: add a containerd or gVisor one on Settings, Components`);
    await router.navigate({ to: "/components/$id", params: { id: c.id }, hash: "gpu" });
  } catch (e) {
    toast({ title: "Couldn't open the backend's settings", description: errorText(e), tone: "danger" });
  }
}
