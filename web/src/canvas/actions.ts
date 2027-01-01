// Canvas actions (canvas.*, service.*, wire.*, volume.*). Registered once at
// import; the palette lists them, shortcuts run them (shell/hotkeys.ts) and
// the canvas context menus render them through actionItem, so every surface
// does the same thing. Unshipped features stay listed, disabled with the phase.
import {
  AppWindow,
  ArrowUpRight,
  ClipboardPaste,
  Copy,
  CopyPlus,
  Crown,
  Expand,
  FileStack,
  Focus,
  HardDrive,
  History,
  Keyboard,
  LayoutGrid,
  Link2,
  Map as MapIcon,
  Maximize,
  Pencil,
  Plus,
  RefreshCw,
  RefreshCwOff,
  RotateCcw,
  Rocket,
  Scan,
  Server,
  Settings,
  Smile,
  SquareTerminal,
  Trash2,
  Unlink,
  Variable,
  FileCode,
  FolderInput,
  Fingerprint,
  Activity,
  ZoomIn,
  ZoomOut,
  Database,
  Camera,
  FolderOpen,
  Scaling,
  PackageOpen,
  FolderUp,
  UserCog,
  KeyRound,
} from "lucide-react";
import { registerActions, runAction, type Action, type ActionCtx } from "@/actions/registry";
import { builds } from "@/cache/service";
import { groupPartsShown, heldByGroup, isPart, showGroupParts } from "@/data/ha/parts";
import { bindingOf } from "@/lib/binding";
import { getSetting } from "@/settings/store";
import { writeSetting } from "@/settings/screen-write";
import { canvasHandle, getCopied, setCopied, startRename } from "./handle";
import { requestIconPicker, requestVariableFilter, signal } from "@/panel/panel-store";
import { deployFolderTo } from "@/panel/upload";
import { hasSuperuserSetup } from "@/superuser/logic";
import { openSuperuser } from "@/superuser/open";
import { appliedDomainsOf, cardLinks, openUrl } from "./domains";
import * as ops from "./ops";
import { openFileBrowser } from "@/files/store";
import { takeSnapshot } from "@/buckets/snapshots/ops";
import { snapshotBlocked } from "@/files/snapshot";
import { cannotMount } from "@/panel/files/ops";
import { composeIn } from "@/panel/files/menus";
import { fixPermissions, permsBlocked } from "@/panel/volume-perms";

const P2 = "Arrives in P2";

const env = (c: ActionCtx) => c.envId ?? canvasHandle.get()?.envId ?? "";
const canvas = () => canvasHandle.get();

const needCanvas = (c: ActionCtx) => (c.view !== "canvas" || !canvas() ? "Open the canvas first" : false);
const needSome = (c: ActionCtx) => needCanvas(c) || (c.targets.length ? false : "Select a service first");
const needOne = (c: ActionCtx) => needCanvas(c) || (c.targets.length === 1 ? false : c.targets.length ? "Select a single service" : "Select a service first");
const res = (c: ActionCtx) => (c.targets[0] ? ops.resourceOf(env(c), c.targets[0]) : undefined);
/** The targeted volume: an attached volume's tab or a standalone volume card. */
const vol = (c: ActionCtx) => (c.targets.length === 1 ? ops.volumeOf(env(c), c.targets[0]!) : undefined);
const needVolume = (c: ActionCtx) => needCanvas(c) || (vol(c) ? false : "Select a volume first");
/** Why a high-availability group keeps a target as it is (D360). partsOnly: its database may. */
const inGroup = (c: ActionCtx, partsOnly = false) => {
  const all = ops.view(env(c))?.resources ?? [];
  return heldByGroup(all.find((r) => c.targets.includes(r.id) && (partsOnly ? isPart(r) : r.ha)), all);
};
const volumeInGroup = (c: ActionCtx) => heldByGroup(vol(c)?.owner, ops.view(env(c))?.resources);
/** The card's first applied web domain (D75), or the legacy url. */
const firstUrl = (c: ActionCtx) => cardLinks(res(c))[0]?.url;
const noUrl = (c: ActionCtx) =>
  firstUrl(c) ? false : appliedDomainsOf(res(c)?.config?.domains).length ? "No applied public domain yet: apply the staged domain first" : "No public domain: add one in Settings › Networking";
/** The ones of the targets that Kild builds. */
const built = (c: ActionCtx) => c.targets.filter((id) => builds(ops.resourceOf(env(c), id)));
const plural = (c: ActionCtx, one: string, many: string) => (c.targets.length > 1 ? many.replace("#", String(c.targets.length)) : one);

/** Editing text or with text selected: leave ⌘C, ⌘V, ⌘A to the browser. */
function textBusy(): string | false {
  const el = document.activeElement as HTMLElement | null;
  if (el && (el.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName))) return "Editing text";
  const sel = window.getSelection();
  return sel && !sel.isCollapsed && sel.toString().trim() ? "Text is selected" : false;
}

const dialogOpen = () => !!document.querySelector('[role="dialog"], [role="alertdialog"]');

function tab(id: string, title: string, t: string, icon: Action["icon"], shortcut?: string[]): Action {
  return {
    id,
    title,
    group: "Service",
    icon,
    shortcut,
    disabled: (c) => needOne(c) || (t === "variables" && res(c)?.kind === "vm" ? "A machine has no variables: set what it needs with cloud-init, or over SSH" : false),
    run: (c) => canvas()?.openResource(c.targets[0]!, t),
  };
}

const actions: Action[] = [
  // ---------------------------------------------------------------- canvas
  { id: "canvas.add", title: "Add service…", group: "Canvas", icon: Plus, shortcut: ["a"], keywords: ["new", "deploy", "create", "repo", "image", "compose", "template"], disabled: needCanvas, run: () => canvas()?.openAdd("any") },
  { id: "canvas.addDatabase", title: "Add database…", group: "Canvas", icon: Database, keywords: ["postgres", "redis", "mysql"], disabled: needCanvas, run: () => canvas()?.openAdd("database") },
  { id: "canvas.addVolume", title: "Add volume…", group: "Canvas", icon: HardDrive, keywords: ["disk", "storage", "persist"], disabled: needCanvas, run: () => canvas()?.openAdd("volume") },
  { id: "canvas.addFolder", title: "Add from a folder…", group: "Canvas", icon: FolderUp, keywords: ["upload", "local", "files", "kild up"], disabled: needCanvas, run: () => canvas()?.openAdd("folder") },
  { id: "canvas.fromTemplate", title: "From template…", group: "Canvas", icon: FileStack, disabled: needCanvas, run: () => canvas()?.openAdd("template") },
  {
    id: "canvas.paste",
    title: () => (getCopied().length > 1 ? `Paste ${getCopied().length} services` : "Paste"),
    group: "Canvas",
    icon: ClipboardPaste,
    shortcut: ["mod", "v"],
    disabled: (c) => needCanvas(c) || textBusy() || (getCopied().length ? false : "Nothing copied yet"),
    run: async (c) => {
      const ids = await ops.duplicate(env(c), getCopied());
      if (ids.length) canvas()?.select(ids);
    },
  },
  { id: "canvas.selectAll", title: "Select all", group: "Canvas", icon: Scan, shortcut: ["mod", "a"], disabled: (c) => needCanvas(c) || textBusy(), run: () => canvas()?.selectAll() },
  {
    id: "canvas.clearSelection",
    title: "Clear selection",
    group: "Canvas",
    shortcut: ["escape"],
    when: () => false,
    disabled: (c) => needCanvas(c) || (dialogOpen() ? "A dialog is open" : false) || (c.selection.length ? false : "Nothing selected"),
    run: () => canvas()?.select([]),
  },
  { id: "canvas.autoLayout", title: "Auto-layout", group: "Canvas", icon: LayoutGrid, shortcut: ["shift", "l"], keywords: ["tidy", "arrange"], disabled: needCanvas, run: () => canvas()?.autoLayout() },
  { id: "canvas.fit", title: "Zoom to fit", group: "Canvas", icon: Maximize, shortcut: ["shift", "1"], disabled: needCanvas, run: () => canvas()?.fit() },
  {
    id: "canvas.fitSelection",
    title: "Zoom to selection",
    group: "Canvas",
    icon: Focus,
    shortcut: ["shift", "2"],
    disabled: needSome,
    run: (c) => canvas()?.fit(c.targets),
  },
  { id: "canvas.resetZoom", title: "Reset view", group: "Canvas", icon: Expand, shortcut: ["mod", "0"], keywords: ["100%", "actual size"], disabled: needCanvas, run: () => canvas()?.resetZoom() },
  { id: "canvas.zoomIn", title: "Zoom in", group: "Canvas", icon: ZoomIn, shortcut: ["mod", "="], disabled: needCanvas, run: () => canvas()?.zoomIn() },
  { id: "canvas.zoomOut", title: "Zoom out", group: "Canvas", icon: ZoomOut, shortcut: ["mod", "-"], disabled: needCanvas, run: () => canvas()?.zoomOut() },
  {
    id: "canvas.toggleMinimap",
    title: () => (getSetting("ui.canvas.minimap") ? "Hide minimap" : "Show minimap"),
    group: "Canvas",
    icon: MapIcon,
    shortcut: ["shift", "m"],
    run: () => void writeSetting("ui.canvas.minimap", !getSetting("ui.canvas.minimap")),
  },
  {
    id: "canvas.toggleSnap",
    title: () => (getSetting("ui.canvas.snap") ? "Turn off snap to grid" : "Snap to grid"),
    group: "Canvas",
    icon: LayoutGrid,
    keywords: ["grid"],
    run: () => void writeSetting("ui.canvas.snap", !getSetting("ui.canvas.snap")),
  },
  {
    id: "canvas.toggleGroupParts",
    title: () => (groupPartsShown() ? "Hide parts of groups" : "Show parts of groups"),
    group: "Canvas",
    icon: Crown,
    keywords: ["high availability", "ha", "members", "replicas", "voters", "hidden", "postgres"],
    // Without a group there is nothing to show; one that is on can always be turned off.
    disabled: (c) => (groupPartsShown() || ops.view(env(c))?.resources.some((r) => r.ha) ? false : "No high-availability group in this environment"),
    run: () => showGroupParts(!groupPartsShown()),
  },
  // canvas.addNote is in notes-actions.ts, canvas.export in export-actions.ts (P2b), canvas.addGroup and service.group in groups-actions.ts (D152).
  {
    id: "canvas.review",
    title: "Review staged changes",
    group: "Canvas",
    icon: FileStack,
    disabled: (c) => needCanvas(c) || (ops.view(env(c))?.changeset?.changes.length ? false : "No staged changes"),
    run: () => canvas()?.openReview(),
  },
  {
    id: "canvas.deploy",
    title: "Deploy staged changes",
    keywords: ["restart", "apply"],
    group: "Canvas",
    icon: Rocket,
    disabled: (c) => (env(c) ? false : "Open an environment first") || (ops.view(env(c))?.changeset?.changes.length ? false : "No staged changes"),
    run: (c) => ops.deploy(env(c)),
  },

  // ---------------------------------------------------------------- service
  tab("service.open", "Open", "deployments", AppWindow),
  {
    id: "service.rename",
    title: "Rename",
    group: "Service",
    icon: Pencil,
    shortcut: ["f2"],
    disabled: needOne,
    run: (c) => startRename(c.targets[0]!),
  },
  {
    id: "service.changeIcon",
    title: "Change icon…",
    group: "Service",
    icon: Smile,
    keywords: ["emoji", "logo", "colour", "color"],
    disabled: needOne,
    run: (c) => {
      requestIconPicker(c.targets[0]!);
      canvas()?.openResource(c.targets[0]!);
    },
  },
  { id: "service.copyUrl", title: "Copy URL", group: "Service", icon: Link2, disabled: (c) => needOne(c) || noUrl(c), run: (c) => ops.copyText(firstUrl(c)!, "URL") },
  { id: "service.copyHost", title: "Copy internal hostname", group: "Service", icon: Server, disabled: needOne, run: (c) => ops.copyText(res(c)!.internalHost, "hostname") },
  { id: "service.copyId", title: "Copy id", group: "Service", icon: Copy, disabled: needOne, run: (c) => ops.copyText(c.targets[0]!, "id") },
  {
    id: "service.openUrl",
    title: "Open URL",
    group: "Service",
    icon: ArrowUpRight,
    shortcut: ["o"],
    disabled: (c) => needOne(c) || noUrl(c),
    run: (c) => openUrl(firstUrl(c)!),
  },
  {
    id: "service.redeploy",
    title: (c) => plural(c, "Redeploy", "Redeploy all #"),
    group: "Service",
    icon: RefreshCw,
    shortcut: ["r"],
    disabled: needSome,
    run: (c) => ops.redeploy(env(c), c.targets),
  },
  {
    id: "service.redeployFresh",
    title: (c) => plural(c, "Redeploy without the cache", "Redeploy all # without the cache"),
    keywords: ["no-cache", "build cache", "rebuild", "from scratch", "clean build"],
    group: "Service",
    icon: RefreshCwOff,
    disabled: (c) => needSome(c) || (built(c).length ? false : "Kild builds none of this"),
    run: (c) => ops.redeploy(env(c), c.targets, built(c)),
  },
  {
    id: "service.upload",
    title: "Deploy a folder…",
    keywords: ["upload", "kild up", "folder", "files", "local"],
    group: "Service",
    icon: FolderUp,
    disabled: (c) => needOne(c) || (res(c)?.kind === "service" ? false : "Only services build from source"),
    run: (c) => deployFolderTo(env(c), c.targets[0]!),
  },
  {
    id: "service.restart",
    title: (c) => plural(c, "Restart", "Restart all #"),
    group: "Service",
    icon: RotateCcw,
    shortcut: ["shift", "r"],
    disabled: needSome,
    run: (c) => (c.targets.length === 1 && res(c)?.kind === "vm" ? runAction("vm.restart", c) : ops.restart(env(c), c.targets)),
  },
  {
    id: "service.rollback",
    title: "Roll back",
    group: "Service",
    icon: History,
    disabled: (c) => needOne(c) || (res(c)?.status ? false : "Never deployed"),
    run: (c) => ops.rollback(env(c), c.targets[0]!),
  },
  tab("service.deployments", "Deployments", "deployments", Rocket),
  tab("service.variables", "Variables", "variables", Variable),
  tab("service.metrics", "Metrics", "metrics", Activity),
  tab("service.settings", "Settings", "settings", Settings),
  tab("service.shell", "Shell", "shell", SquareTerminal),
  {
    // Context menus only: the palette lists "Superuser setup: <service>" for every service with one (shell/CommandPalette.tsx).
    id: "service.superuser",
    title: "Superuser setup…",
    group: "Service",
    icon: KeyRound,
    keywords: ["admin", "login", "password", "credentials", "setup link", "first user"],
    when: () => false,
    disabled: (c) => needOne(c) || (!hasSuperuserSetup(res(c)?.config) ? "It has no superuser setup: add one in Settings › Superuser" : !res(c)?.status ? "Deploy it first: the login appears once it runs" : false),
    run: (c) => openSuperuser(c.targets[0]!),
  },
  {
    id: "service.duplicate",
    title: (c) => plural(c, "Duplicate", "Duplicate #"),
    group: "Service",
    icon: CopyPlus,
    shortcut: ["mod", "d"],
    disabled: (c) => needSome(c) || (inGroup(c) && "Not for a high-availability group: copy the whole environment instead"),
    run: async (c) => {
      const ids = await ops.duplicate(env(c), c.targets);
      if (ids.length) canvas()?.select(ids);
    },
  },
  {
    id: "service.copy",
    title: (c) => plural(c, "Copy", "Copy #"),
    group: "Service",
    icon: Copy,
    shortcut: ["mod", "c"],
    disabled: (c) => needSome(c) || textBusy() || (inGroup(c) && "Not for a high-availability group: copy the whole environment instead"),
    run: (c) => setCopied(c.targets),
  },
  { id: "service.copyToEnv", title: "Copy to environment…", group: "Service", icon: PackageOpen, disabled: () => P2, run: () => {} },
  {
    id: "service.attachVolume",
    title: "Attach volume…",
    group: "Service",
    icon: HardDrive,
    keywords: ["disk", "storage", "mount"],
    disabled: (c) => needOne(c) || ops.cannotAttach(env(c), c.targets[0]!),
    run: (c) => canvas()?.openAdd("volume", { attachTo: c.targets[0]! }),
  },
  {
    id: "service.mountFile",
    title: "Mount file…",
    group: "Service",
    icon: FileCode,
    keywords: ["config", "file", "secret", "certificate", "nginx.conf"],
    disabled: (c) => needOne(c) || cannotMount(env(c), c.targets[0]!),
    run: (c) => composeIn(c.targets[0]!, "text"),
  },
  {
    id: "service.delete",
    title: (c) => plural(c, "Delete", "Delete #"),
    group: "Service",
    icon: Trash2,
    shortcut: ["backspace"],
    danger: true,
    disabled: (c) => needSome(c) || inGroup(c, true),
    run: (c) => ops.remove(env(c), c.targets),
  },
  // Same as Delete, on the Delete key; hidden from the palette.
  { id: "service.delete.key", title: "Delete", group: "Service", shortcut: ["delete"], when: () => false, disabled: (c) => needSome(c) || inGroup(c, true), run: (c) => ops.remove(env(c), c.targets) },

  // ---------------------------------------------------------------- wire
  {
    id: "wire.showTraffic",
    title: "Show traffic",
    group: "Wire",
    icon: Activity,
    when: (c) => !!c.subject?.a,
    disabled: (c) => (c.subject?.a ? false : "Right-click a wire"),
    run: (c) => canvas()?.openResource(c.subject!.a!, "metrics"),
  },
  // Wires are derived (D42): the references that make one are edited where they live, in Variables.
  {
    id: "wire.showReferences",
    title: "Show references",
    group: "Wire",
    icon: Variable,
    when: (c) => !!c.subject?.a,
    disabled: (c) => (!c.subject?.a ? "Right-click a wire" : c.subject.refFrom ? false : "Traffic only: no variable references"),
    run: (c) => {
      const from = c.subject!.refFrom!;
      requestVariableFilter(from, c.subject!.refKey ?? "");
      canvas()?.openResource(from, "variables");
    },
  },

  // ---------------------------------------------------------------- volume (targets: a volume id: its tab or its card)
  { id: "volume.open", title: "Open", group: "Volume", icon: AppWindow, when: () => false, disabled: needVolume, run: (c) => canvas()?.openResource(c.targets[0]!) },
  {
    id: "volume.browse",
    title: "Browse files",
    group: "Volume",
    icon: FolderOpen,
    keywords: ["files", "explorer", "upload", "download"],
    disabled: needVolume,
    run: (c) => openFileBrowser(c.targets[0]!, vol(c)?.volume.name ?? "volume"),
  },
  {
    id: "volume.fixPermissions",
    title: "Fix permissions…",
    group: "Volume",
    icon: UserCog,
    keywords: ["owner", "chown", "permission denied", "eacces", "uid", "non-root", "user"],
    disabled: (c) => needVolume(c) || permsBlocked(env(c), c.targets[0]!),
    run: (c) => void fixPermissions(env(c), c.targets[0]!),
  },
  { id: "volume.snapshot", title: "Snapshot", group: "Volume", icon: Camera, keywords: ["backup", "point in time"], disabled: (c) => needVolume(c) || snapshotBlocked(env(c), c.targets[0]!), run: (c) => void takeSnapshot(env(c), c.targets[0]!) },
  {
    id: "volume.resize",
    title: "Resize…",
    group: "Volume",
    icon: Scaling,
    keywords: ["grow", "size", "disk"],
    disabled: (c) => needVolume(c) || volumeInGroup(c),
    run: (c) => {
      canvas()?.openResource(c.targets[0]!);
      signal("volume.resize");
    },
  },
  {
    id: "volume.mountPath",
    title: "Change mount path…",
    group: "Volume",
    icon: FolderInput,
    disabled: (c) => needVolume(c) || (vol(c)?.owner ? volumeInGroup(c) : "Not attached to a service"),
    run: (c) => {
      canvas()?.openResource(c.targets[0]!);
      signal("volume.mount");
    },
  },
  {
    id: "volume.detach",
    title: "Detach",
    group: "Volume",
    icon: Unlink,
    disabled: (c) => needVolume(c) || (vol(c)?.owner ? volumeInGroup(c) : "Not attached to a service"),
    run: (c) => ops.detachVolume(env(c), c.targets[0]!),
  },
  { id: "volume.delete", title: "Delete volume", group: "Volume", icon: Trash2, danger: true, disabled: (c) => needVolume(c) || volumeInGroup(c), run: (c) => ops.deleteVolume(env(c), c.targets[0]!) },
  {
    id: "volume.copyName",
    title: "Copy volume name",
    group: "Volume",
    icon: Copy,
    when: () => false,
    disabled: needVolume,
    run: (c) => ops.copyText(vol(c)!.volume.name, "volume name"),
  },
  {
    id: "volume.copyMount",
    title: "Copy mount path",
    group: "Volume",
    icon: Copy,
    when: () => false,
    disabled: (c) => needVolume(c) || (vol(c)?.volume.mountPath ? false : "Not attached to a service"),
    run: (c) => ops.copyText(vol(c)!.volume.mountPath, "mount path"),
  },
  { id: "volume.copyId", title: "Copy volume id", group: "Volume", icon: Fingerprint, when: () => false, disabled: needVolume, run: (c) => ops.copyText(c.targets[0]!, "id") },
];

// Arrow keys nudge the selection (Shift: ten times as far), like Figma.
const nudges: [string, string, number, number][] = [
  ["up", "arrowup", 0, -1],
  ["down", "arrowdown", 0, 1],
  ["left", "arrowleft", -1, 0],
  ["right", "arrowright", 1, 0],
];
for (const [name, key, dx, dy] of nudges)
  for (const big of [false, true])
    actions.push({
      id: `canvas.nudge.${name}${big ? ".far" : ""}`,
      title: `Nudge ${name}`,
      group: "Canvas",
      icon: Keyboard,
      shortcut: big ? ["shift", key] : [key],
      when: () => false,
      disabled: (c) => needSome(c) || (dialogOpen() ? "A dialog is open" : false),
      run: () => {
        const s = getSetting("ui.canvas.nudge") * (big ? 10 : 1);
        canvas()?.nudge(dx * s, dy * s);
      },
    });

// Alt+arrows (configurable) move focus and selection between services spatially.
for (const dir of ["left", "right", "up", "down"] as const)
  actions.push({
    id: `canvas.focus.${dir}`,
    title: `Focus the service ${dir === "up" ? "above" : dir === "down" ? "below" : `to the ${dir}`}`,
    group: "Canvas",
    icon: Focus,
    get shortcut() {
      return bindingOf(`ui.canvas.keys.focus_${dir}`);
    },
    disabled: (c) => needCanvas(c) || (dialogOpen() ? "A dialog is open" : false),
    run: () => canvas()?.focusDir(dir),
  });

registerActions(actions);
