// What a hub card does, outside React so the card menu, the sheet and the
// palette share it: Deploy to an environment (navigate there, then open the
// existing Add form once that canvas is mounted), fetch the source, duplicate
// into the current workspace, delete, report, copy a link, and the card menu.
import { ArrowUpRight, Bug, Copy, CopyPlus, Download, FileCode2, Link2, Rocket, Trash2 } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import { projectsQuery, qk } from "@/api/queries";
import type { Environment, Project } from "@/api/types";
import { getAppContext, type AppContext } from "@/app/context";
import { lastLocation } from "@/app/last";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { canvasHandle } from "@/canvas/handle";
import { copy, errorText } from "@/panel/ops";
import { getSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { refreshContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { templateHubApi, templatesApi } from "../api";
import { currentWorkspace, reportUrl } from "./logic";
import type { HubEntry, TemplateWorkspace } from "./types";

export const hk = {
  hub: ["templates", "hub"] as const,
  workspaces: ["templates", "workspaces"] as const,
  source: (e: Pick<HubEntry, "id" | "workspaceId" | "private">) => ["templates", "source", e.private ? (e.workspaceId ?? "") : "", e.id] as const,
};

/** Where templates can be kept, and whether you may save and delete there. */
export const useTemplateWorkspaces = () => useQuery({ queryKey: hk.workspaces, queryFn: () => templateHubApi.workspaces(), staleTime: 30_000, retry: false });

export const lookOnly = (name = "this workspace") => `You can only look at ${name}. Ask one of its admins for the role Member.`;

/** Why Delete is off for a workspace's template; render code passes useTemplateWorkspaces().data. Unknown: the server decides. */
export const noDelete = (e: HubEntry, list = queryClient.getQueryData<TemplateWorkspace[]>(hk.workspaces)): string | false =>
  list?.find((w) => w.id === e.workspaceId)?.canEdit === false && lookOnly(e.workspaceName);

type Projects = { projects: Project[]; environments: Environment[] };
const projects = () => queryClient.getQueryData<Projects>(qk.projects);

/** The workspace new templates are saved to (the open project's). Render code passes useProjects().data and useAppContext(). */
export function workspaceOf(data: Projects | undefined, ctx: AppContext): string | undefined {
  return currentWorkspace(data?.projects ?? [], ctx.projectId, lastLocation().projectId);
}

/** workspaceOf from the stores' current values, for event handlers. */
export const workspaceNow = () => workspaceOf(projects(), getAppContext());

/** The template file: a bundled template from the gallery, a private one from its workspace. */
export async function sourceOf(e: HubEntry): Promise<string> {
  const src = e.private ? (await templateHubApi.privateGet(e.workspaceId!, e.id)).source : (await templatesApi.get(e.id)).source;
  if (!src) throw new Error(`The server sent ${e.title} without its file. Reload the page; if it stays empty, the template's record is damaged: delete it and save it again.`);
  return src;
}

export const fetchSource = (e: HubEntry) => queryClient.fetchQuery({ queryKey: hk.source(e), queryFn: () => sourceOf(e), staleTime: 60_000 });

/** Saves text as a file. */
export function download(name: string, text: string) {
  const url = URL.createObjectURL(new Blob([text], { type: "application/yaml" }));
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  a.click();
  setTimeout(() => URL.revokeObjectURL(url));
}

/** Downloads the template's file, named after its id: added again, it is known by that name. */
export const downloadTemplate = (e: HubEntry) =>
  fetchSource(e).then(
    (t) => download(`${e.id}.yaml`, t),
    (err: unknown) => void toast({ title: `Couldn't download ${e.title}`, description: errorText(err), tone: "danger" }),
  );

/** Opens the template's sheet in the hub. */
export const openInHub = (e: Pick<HubEntry, "id" | "workspaceId">) => void router.navigate({ to: "/templates/$id", params: { id: e.id }, search: { ws: e.workspaceId } });

/** Opens `/p/<project>/e/<env>` and, once its canvas is mounted, the Add form for this template. */
export async function deployTo(e: HubEntry, projectId: string, envId: string) {
  if (e.broken) return;
  let text = "";
  if (e.private) {
    try {
      text = await fetchSource(e);
    } catch (err) {
      toast({ title: `Couldn't read ${e.title}`, description: errorText(err), tone: "danger" });
      return;
    }
  }
  await router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId, envId } });
  const path = router.state.location.pathname;
  // shortcut: polls once a frame until that canvas publishes its handle or the person leaves; subscribe to canvasHandle instead if handle.ts grows a subscribe().
  const open = () => {
    // Left the canvas meanwhile: the person changed their mind, so drop it.
    if (router.state.location.pathname !== path) return;
    const c = canvasHandle.get();
    if (!c || c.envId !== envId) return void requestAnimationFrame(open);
    if (e.private) c.openAdd("compose", { text, skip: [] });
    else c.openAdd("template", { template: e.id, values: {}, name: "" });
  };
  open();
}

/** "Deploy to ▸": this environment first, then every project's environments. Render code passes useProjects().data and useAppContext(). */
export function deployEntries(e: HubEntry, data: Projects | undefined, ctx: AppContext): MenuEntry[] {
  if (!data) {
    void queryClient.fetchQuery(projectsQuery).then(refreshContextMenu, () => {});
    return [{ kind: "label", label: "Loading projects…" }];
  }
  const here = data.environments.find((x) => x.id === ctx.envId);
  const hereProject = here && data.projects.find((p) => p.id === here.projectId);
  const envItem = (env: Environment, label = env.name): MenuEntry => ({ kind: "item", label, onSelect: () => void deployTo(e, env.projectId, env.id) });
  const envsOf = (p: Project) => data.environments.filter((x) => x.projectId === p.id);
  const out: MenuEntry[] = [];
  if (here && hereProject) out.push(envItem(here, `${hereProject.name} › ${here.name}`), { kind: "separator" });
  if (!data.projects.length) return [{ kind: "label", label: "No projects yet: create one first (New project…)" }];
  if (data.projects.length === 1) return [...out, { kind: "label", label: data.projects[0]!.name }, ...envsOf(data.projects[0]!).map((x) => envItem(x))];
  return [
    ...out,
    ...data.projects.map(
      (p): MenuEntry => ({ kind: "submenu", label: p.name, disabled: envsOf(p).length ? false : "This project has no environment", items: envsOf(p).map((x) => envItem(x)) }),
    ),
  ];
}

/** Saves a copy of the template's file into the current workspace; the toast opens it. */
export async function duplicate(e: HubEntry) {
  const ws = workspaceNow();
  if (!ws) {
    toast({ title: "No workspace to save to", description: "Templates are saved to the workspace of a project. Create a project first, then duplicate it again.", tone: "danger" });
    return;
  }
  try {
    const source = await fetchSource(e);
    const t = await templateHubApi.privateSave(ws, { source, title: e.private ? `${e.title} copy` : e.title });
    await queryClient.invalidateQueries({ queryKey: hk.hub });
    toast({
      title: `Saved “${t.title}” to ${t.workspaceName ?? "your workspace"}`,
      tone: "success",
      action: { label: "Open", onClick: () => openInHub(t) },
    });
  } catch (err) {
    toast({ title: `Couldn't duplicate ${e.title}`, description: errorText(err), tone: "danger" });
  }
}

/** Deletes a workspace template after a confirmation. Resolves true when it is gone. */
export async function removePrivate(e: HubEntry): Promise<boolean> {
  if (!e.private || !e.workspaceId) return false;
  const ok = await confirm({
    title: `Delete “${e.title}”?`,
    body: `It is removed from ${e.workspaceName ?? "the workspace"} for everyone. Services already deployed from it are not touched.`,
    confirmLabel: "Delete template",
    danger: true,
  });
  if (!ok) return false;
  try {
    await templateHubApi.privateDelete(e.workspaceId, e.id);
    await queryClient.invalidateQueries({ queryKey: hk.hub });
    toast({ title: `Deleted “${e.title}”`, tone: "success" });
    return true;
  } catch (err) {
    toast({ title: `Couldn't delete ${e.title}`, description: errorText(err), tone: "danger" });
    return false;
  }
}

export const linkOf = (e: HubEntry) => `${location.origin}/templates/${encodeURIComponent(e.id)}${e.workspaceId ? `?ws=${encodeURIComponent(e.workspaceId)}` : ""}`;

/** Opens ui.templates.report_url with the template and its error filled in. */
export function report(e: HubEntry) {
  const url = reportUrl(getSetting("ui.templates.report_url"), e);
  if (url) window.open(url, "_blank", "noopener");
}

/** Why Report broken is off; render code passes useSetting("ui.templates.report_url"). */
export const reportDisabled = (url: string) => (url.trim() ? false : "Set ui.templates.report_url to where reports go");

/** The card's menu: the fastest actions first; the sheet has each of them too. */
export function cardMenu(e: HubEntry, open: { sheet(): void; source(): void }): MenuEntry[] {
  return [
    e.broken
      ? { kind: "item", label: "Deploy to…", icon: Rocket, disabled: `Not deployable: ${e.broken.what}`, onSelect: () => {} }
      : { kind: "submenu", label: "Deploy to", icon: Rocket, items: deployEntries(e, projects(), getAppContext()) },
    { kind: "item", label: "Details", icon: ArrowUpRight, shortcut: ["enter"], onSelect: open.sheet },
    { kind: "item", label: "View source", icon: FileCode2, onSelect: open.source },
    { kind: "item", label: "Download", icon: Download, disabled: e.broken && !e.private ? "It doesn't load, so there is nothing to download" : false, onSelect: () => void downloadTemplate(e) },
    { kind: "separator" },
    { kind: "item", label: "Copy link", icon: Link2, onSelect: () => void copy(linkOf(e), "the link") },
    { kind: "item", label: "Copy template id", icon: Copy, onSelect: () => void copy(e.id, "the template id") },
    { kind: "item", label: "Duplicate as my template", icon: CopyPlus, disabled: e.broken && !e.private ? "It doesn't load, so there is nothing to copy" : false, onSelect: () => void duplicate(e) },
    { kind: "item", label: "Report broken…", icon: Bug, disabled: reportDisabled(getSetting("ui.templates.report_url")), onSelect: () => report(e) },
    ...(e.private ? ([{ kind: "separator" }, { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: noDelete(e), onSelect: () => void removePrivate(e) }] as MenuEntry[]) : []),
  ];
}
