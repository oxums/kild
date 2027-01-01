// Context menus for cache surfaces: projects and services in the usage list,
// pull-through upstreams, followed services, and the entries the canvas
// service menu adds. Every entry is also a button somewhere.
import { Box, Check, ClipboardCopy, Eraser, Fingerprint, Link, Power, PowerOff, Rocket, Scissors, SkipForward, SquareTerminal, Trash2, Wifi, RefreshCcwDot, SlidersHorizontal, Users } from "lucide-react";
import { actionItem } from "@/actions/registry";
import { router } from "@/app/router";
import { mentionItem, projectMention, resourceMention } from "@/assistant/mention-menu";
import { resourceOf } from "@/canvas/ops";
import type { MenuEntry } from "@/ui/menu-types";
import { cannotApply, runCommand, updateBusy, type ToolShell } from "./logic";
import * as ops from "./ops";
import { builds, clearServiceCache } from "./service";
import type { CacheProjectUsage, CacheServiceUsage, MirrorUpstream, NodeImage, ToolCachesView, ToolCacheView, UpdateState } from "./types";

const sep: MenuEntry = { kind: "separator" };

/** Clear build cache… or Check for a new image for a canvas service; empty for anything else. */
export function cacheMenu(envId: string, id: string): MenuEntry[] {
  const r = resourceOf(envId, id);
  if (!r?.source) return [];
  const t = { targets: [id], envId };
  if (builds(r)) return [actionItem("cache.clear", t, "Clear build cache…")];
  if (r.source.image) return [actionItem("image.checkUpdate", t, "Check for a new image")];
  return [];
}

export function projectMenu(p: CacheProjectUsage, maxAgeMs: number): MenuEntry[] {
  return [
    { kind: "item", label: "Prune now…", icon: Scissors, onSelect: () => void ops.pruneProject(p, maxAgeMs) },
    mentionItem(projectMention(p.id, p.name)),
    { kind: "item", label: "Copy id", icon: Fingerprint, onSelect: () => void ops.copy(p.id, "project id") },
    sep,
    { kind: "item", label: "Clear every cache…", icon: Trash2, danger: true, disabled: p.bytes ? false : "Nothing cached", onSelect: () => void ops.clearCache(p.id, p.name) },
  ];
}

export function serviceMenu(_projectId: string, s: CacheServiceUsage): MenuEntry[] {
  return [
    mentionItem(resourceMention("", s.id, s.name)),
    { kind: "item", label: "Copy id", icon: Fingerprint, onSelect: () => void ops.copy(s.id, "service id") },
    sep,
    { kind: "item", label: "Clear build cache…", icon: Eraser, danger: true, disabled: s.bytes || s.entries ? false : "Nothing cached", onSelect: () => void clearServiceCache(s.id, s.name) },
  ];
}

export function imageMenu(im: NodeImage, node?: string): MenuEntry[] {
  const sbx = im.sandboxes ?? [];
  const needed = im.neededBy ?? [];
  const inUse = sbx.length ? `Sandbox ${sbx.map((x) => x.name || x.id).join(", ")} runs it: delete the sandbox first` : "A service or sandbox runs it";
  return [
    ...sbx.map((x): MenuEntry => ({
      kind: "item",
      label: `Open sandbox ${x.name || x.id}`,
      icon: Box,
      onSelect: () => void router.navigate({ to: "/p/$projectId/e/$envId/sandboxes", params: { projectId: x.projectId, envId: x.environmentId }, search: { sb: x.id } }),
    })),
    ...needed.map((x): MenuEntry => ({
      kind: "item",
      label: `Open ${x.name}`,
      icon: Box,
      onSelect: () => void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: x.projectId, envId: x.environmentId }, search: { sel: x.resourceId } }),
    })),
    ...(sbx.length || needed.length ? [sep] : []),
    { kind: "item", label: "Copy reference", icon: ClipboardCopy, onSelect: () => void ops.copy(im.ref, "image reference") },
    { kind: "item", label: "Copy digest", icon: Fingerprint, disabled: im.digest ? false : "No digest", onSelect: () => void ops.copy(im.digest, "digest") },
    sep,
    { kind: "item", label: "Remove image…", icon: Trash2, danger: true, disabled: im.inUse ? inUse : needed.length ? `${needed[0]!.name} starts from it again` : false, onSelect: () => void ops.removeImage(im.ref, im.sizeBytes, im.namespace, node) },
  ];
}

export function upstreamMenu(u: MirrorUpstream, showHosts: () => void): MenuEntry[] {
  return [
    { kind: "item", label: "Check connection", icon: Wifi, onSelect: () => void ops.checkMirror(u.name) },
    { kind: "item", label: "Copy pull path", icon: ClipboardCopy, onSelect: () => void ops.copy(u.path, "pull path") },
    { kind: "item", label: "containerd and BuildKit config…", icon: Check, onSelect: showHosts },
    sep,
    { kind: "item", label: "Empty cache…", icon: Trash2, danger: true, disabled: u.images ? false : "Nothing cached", onSelect: () => void ops.purgeMirror(u) },
  ];
}

export function updateMenu(u: UpdateState): MenuEntry[] {
  const pending = !!u.latest && u.latest !== u.current;
  return [
    { kind: "item", label: "Check now", icon: RefreshCcwDot, disabled: updateBusy(u) ? "An update is rolling out" : false, onSelect: () => void ops.checkUpdate(u.resourceId, u.name) },
    { kind: "item", label: "Deploy newest", icon: Rocket, disabled: cannotApply(u), onSelect: () => void ops.applyUpdate(u) },
    { kind: "item", label: "Skip this image…", icon: SkipForward, disabled: pending && !updateBusy(u) ? false : "No new image to skip", onSelect: () => void ops.skipUpdate(u) },
    sep,
    { kind: "item", label: "Copy image", icon: ClipboardCopy, onSelect: () => void ops.copy(u.image, "image") },
    { kind: "item", label: "Copy newest digest", icon: Fingerprint, disabled: u.latest ? false : "Not checked yet", onSelect: () => void ops.copy(u.latest ?? "", "digest") },
  ];
}

/** A tool cache row: copy its settings, open them, switch it, clear it. */
export function toolMenu(project: { id: string; name: string }, v: Pick<ToolCachesView, "sharedManage">, t: ToolCacheView, shell: ToolShell, openSheet: () => void, off: string | false): MenuEntry[] {
  const { dockerfile, command } = t;
  return [
    ...(dockerfile ? [{ kind: "item", label: "Copy Dockerfile line", icon: ClipboardCopy, onSelect: () => void ops.copy(dockerfile, "Dockerfile line") } satisfies MenuEntry] : []),
    ...(command ? [{ kind: "item", label: "Copy command", icon: SquareTerminal, onSelect: () => void ops.copy(runCommand(command, project.id), "command") } satisfies MenuEntry] : []),
    ...(t.remote
      ? ([
          { kind: "item", label: "Copy settings", icon: ClipboardCopy, disabled: off, onSelect: () => void ops.copyToolSettings(project.id, t.id, t.name, shell) },
          { kind: "item", label: "Copy cache URL", icon: Link, onSelect: () => void ops.copy(t.url, `${t.name} cache URL`) },
        ] satisfies MenuEntry[])
      : []),
    { kind: "item", label: "Set up…", icon: SlidersHorizontal, disabled: off, onSelect: openSheet },
    sep,
    t.enabled
      ? { kind: "item", label: "Turn off", icon: PowerOff, onSelect: () => void ops.toggleTool(project.id, t, false) }
      : { kind: "item", label: "Turn on", icon: Power, onSelect: () => void ops.toggleTool(project.id, t, true) },
    { kind: "item", label: "Clear cache…", icon: Trash2, danger: true, disabled: t.bytes || t.entries ? false : "This project has nothing of its own", onSelect: () => void ops.clearTool(project.id, project.name, t) },
    ...(t.sharedBytes ? [{ kind: "item", label: "Clear for all projects…", icon: Trash2, danger: true, disabled: v.sharedManage ? false : "Only who manages the workspace may clear what its projects share", onSelect: () => void ops.clearShared(project.id, t) } satisfies MenuEntry] : []),
  ];
}

/** The row that says whether a project shares its tool caches. */
export function shareMenu(project: string, v: Pick<ToolCachesView, "sharing" | "sharingOff">): MenuEntry[] {
  const above = v.sharingOff && v.sharingOff !== "project" ? `Off for the whole ${v.sharingOff}` : !v.sharing && !v.sharingOff && "This project keeps its cache in another place";
  return [
    { kind: "item", label: v.sharing ? "Stop sharing" : "Share", icon: Users, disabled: above, onSelect: () => void ops.setSharing(project, !v.sharing) },
    { kind: "item", label: "Open the setting", icon: SlidersHorizontal, onSelect: () => void router.navigate({ to: "/settings", search: { scope: `project:${project}` }, hash: ops.SHARE }) },
  ];
}
