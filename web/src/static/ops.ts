// What the static site screens do: roll back (confirmed, with an undo), copy,
// open, jump to a deployment's files or logs. Every surface (row buttons,
// context menus, the ⋯ menu) calls these, so they behave the same.
import { Copy, Eye, ExternalLink, FileText, FolderTree, Hash, Link, Link2, RotateCcw, ScrollText } from "lucide-react";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { copy } from "@/backups/ops";
import { ago, bytes } from "@/lib/format";
import { errorText } from "@/panel/ops";
import { getPanel, openDeployment } from "@/panel/panel-store";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { staticApi, staticKey, type StaticDeploy, type StaticFile, type StaticSite } from "./api";
import { fileUrl, filesLabel, originLabel, previewBlock, rollbackBlock } from "./logic";

// ---- optimistic "going live" marks, so the live pill moves the moment you confirm ----

let goingLive: ReadonlyMap<string, string> = new Map();
const golisteners = new Set<() => void>();
const setGoing = (siteId: string, dep: string | null) => {
  const m = new Map(goingLive);
  if (dep) m.set(siteId, dep);
  else m.delete(siteId);
  goingLive = m;
  golisteners.forEach((f) => f());
};
export const goingLiveStore = {
  subscribe: (f: () => void) => (golisteners.add(f), () => void golisteners.delete(f)),
  get: (siteId: string) => goingLive.get(siteId),
};

/** Rolls the site back to d after a confirmation that names what goes live; resolves whether it did. */
export async function rollbackTo(site: StaticSite, d: StaticDeploy): Promise<boolean> {
  const block = rollbackBlock(d, site.keep);
  if (block) {
    toast({ title: `Can't roll back to “${d.title}”`, description: `${block}.`, tone: "danger" });
    return false;
  }
  const what = [originLabel(d), filesLabel(d.files), bytes(d.bytes), `deployed ${ago(d.createdAt)}`].filter(Boolean).join(" · ");
  const ok = await confirm({
    title: `Roll ${site.name} back to “${d.title}”?`,
    body: `${what}. It goes live at once: no build and no upload, one switch on the server. ${site.live ? `“${site.live.title}” stops being served and stays kept, so you can switch back the same way.` : ""} The site's current settings (proxy rules, domains) stay as they are.`,
    confirmLabel: "Roll back",
  });
  if (!ok) return false;
  const prev = site.live;
  setGoing(site.id, d.deploymentId);
  try {
    const dep = await staticApi.rollback(site.id, d.deploymentId);
    toast({
      title: `${site.name} is rolling back to “${d.title}”`,
      description: "Live in a moment: every new request gets those files.",
      tone: "success",
      action: { label: "Logs", onClick: () => openDeployment(site.id, dep.id, "build") },
      undo: prev && prev.kept ? () => staticApi.rollback(site.id, prev.deploymentId).then(refresh(site.id)) : undefined,
    });
    return true;
  } catch (e) {
    toast({ title: `Couldn't roll ${site.name} back`, description: errorText(e), tone: "danger" });
    return false;
  } finally {
    await refresh(site.id)();
    setGoing(site.id, null);
  }
}

const refresh = (id: string) => () =>
  Promise.all([queryClient.invalidateQueries({ queryKey: staticKey.all(id) }), queryClient.invalidateQueries({ queryKey: qk.deployments(id) })]).then(() => undefined);

// ---- the Files tab's deployment, picked from a Deployments row ----

const filesPick = new Map<string, string>();
/** Opens the Files tab on a deployment's files. */
export function viewFiles(siteId: string, deploymentId: string) {
  filesPick.set(siteId, deploymentId);
  getPanel()?.setTab("files");
}
export function takeFilesPick(siteId: string): string | undefined {
  const v = filesPick.get(siteId);
  filesPick.delete(siteId);
  return v;
}

const open = (url: string) => window.open(url, "_blank", "noopener,noreferrer");
/** Opens a deployment's preview in a new tab. */
export function openPreview(url: string): void {
  open(url);
}
const noUrl = "The site has no domain yet: add one in Settings › Networking";

/** A deployment row's menu (context menu and the ⋯ button). */
export function deployMenu(site: StaticSite, d: StaticDeploy): MenuEntry[] {
  const block = rollbackBlock(d, site.keep);
  const noPreview = previewBlock(d, site);
  return [
    { kind: "item", label: "Open preview", icon: Eye, disabled: noPreview, onSelect: () => d.previewUrl && openPreview(d.previewUrl) },
    { kind: "item", label: "Copy preview URL", icon: Link, disabled: noPreview, onSelect: () => d.previewUrl && void copy(d.previewUrl, "the preview's URL") },
    { kind: "item", label: "Roll back to this…", icon: RotateCcw, disabled: block, onSelect: () => void rollbackTo(site, d) },
    { kind: "separator" },
    { kind: "item", label: "Open site", icon: ExternalLink, disabled: site.url ? false : noUrl, onSelect: () => site.url && open(site.url) },
    { kind: "item", label: "Copy URL", icon: Link2, disabled: site.url ? false : noUrl, onSelect: () => site.url && void copy(site.url, "the site's URL") },
    { kind: "item", label: "Copy deployment id", icon: Copy, onSelect: () => void copy(d.deploymentId, "the deployment id") },
    { kind: "separator" },
    { kind: "item", label: "View files", icon: FolderTree, disabled: d.kept ? false : `Its files were cleaned up (static.deployments.keep is ${site.keep})`, onSelect: () => viewFiles(site.id, d.deploymentId) },
    { kind: "item", label: "View logs", icon: ScrollText, onSelect: () => openDeployment(site.id, d.deploymentId, "build") },
  ];
}

/** A file row's menu. */
export function fileMenu(site: StaticSite | undefined, f: StaticFile, live: boolean, preview?: string): MenuEntry[] {
  const url = live ? fileUrl(site?.url, f.path) : fileUrl(preview, f.path); // a kept deployment's file opens on its preview
  const why = live ? (!site?.url ? noUrl : false) : !preview ? "This deployment has no preview address (see its row's menu): roll back to it to open its files" : false;
  return [
    { kind: "item", label: live ? "Open" : "Open in preview", icon: ExternalLink, disabled: why, onSelect: () => url && open(url) },
    { kind: "item", label: "Copy URL", icon: Link2, disabled: why, onSelect: () => url && void copy(url, "the file's URL") },
    { kind: "separator" },
    { kind: "item", label: "Copy path", icon: FileText, onSelect: () => void copy(f.path, "the path") },
    { kind: "item", label: "Copy hash", icon: Hash, onSelect: () => void copy(f.hash, "the SHA-256") },
  ];
}
