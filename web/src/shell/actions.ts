// Global actions: navigation, the shell's own overlays and undo / redo.
import { Box, Boxes, ChartSpline, Command, Grip, KeyRound, Keyboard, Link2, LogOut, Pencil, Plus, Smile, Redo2, RefreshCw, Settings, ArrowLeftRight, Stethoscope, Trash2, Undo2, BellRing } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { Environment, Icon, Project, Session } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { bindingOf } from "@/lib/binding";
import { signal } from "@/panel/panel-store";
import { canRedo, canUndo, peekRedo, peekUndo, redo, undo } from "@/lib/undo";
import { openRecoveryKey, rotateMasterKey } from "@/settings/security";
import { getSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { isMac, typingNow } from "./hotkeys";
import { setOverlay, toggleOverlay } from "./overlays";
import { noSwitch, step as stepTo } from "./switcher";
// GitHub source actions ("Create GitHub App…", "Connect your GitHub account…") and the ?github= return toast.
import "@/sources/actions";
import "@/notify/actions";
import "@/notify/webhooks/actions";
import "@/backups/actions";
// Build cache and image update actions (cache.*, image.*, nav.cache).
import "@/cache/actions";
// Automatic updates of deployed apps (nav.updates, updates.*).
import "@/updates/actions";
import "@/templates/actions";
// File mount actions (file.*: the file tab's menu, D46).
import "@/panel/files/actions";
import "@/panel/runtime/actions";
// Blue-green and canary release actions (release.*, D196).
import "@/release/actions";
import "@/update/actions";
// Database Data tab actions (data.*: Open data, Query…, Pooling…, Extensions…).
import "@/data/actions";
// Environment actions (env.*: duplicate, sync, protection, change requests) and PR environments (previews.open).
import "@/envs/actions";
// Deploy gates (gates.*: approvals, freeze windows, scheduled changes).
import "@/gates/actions";
// API tokens and federation (nav.tokens, token.create, trust.add).
import "@/tokens/actions";
// Team: members, invites, users, quotas, SSO, linked accounts (nav.team, team.*).
import "@/team/actions";
// Audit log (nav.audit, audit.verify, audit.recent).
import "@/audit/actions";
// Bulk actions on the canvas selection (bulk.redeploy/restart/stop/delete).
import "@/bulk/actions";
// Observability: traces, dashboards, monitors (nav.traces, nav.dashboards, nav.monitors, monitors.new, service.traces/dashboard/newMonitor/copyOtel).
import "@/traces/actions";
import "@/dashboards/actions";
import "@/monitors/actions";
import "@/router/actions";
// Access policies and share links (service.share, service.access; D199).
import "@/access/actions";
// Secret rotation (rotation.rotate/schedule/history/reference; D205).
import "@/rotation/actions";
// Egress page (nav.egress).
import "@/egress/actions";
// Dev boxes (nav.devboxes "Go to dev boxes", devboxes.new, D212).
import "@/devboxes/actions";
// Automations (nav.automations "Go to automations", automation.new, D354).
import "@/automations/actions";
import "@/issues/actions";
import "@/workflows/actions";
// Webhook inspector (nav.captureUrls, service.webhooks, D210).
import "@/inspector/actions";
// kild connect (connect.open: the environment's connect settings and devices).
import "@/connect/actions";
// A project as code (project.exportCode, D376).
import "@/iac/actions";
// Capacity page (nav.capacity, D214).
import "@/insight/actions";
// The machines of this Kild (nav.nodes, nodes.add; D350), and their GPUs (nav.gpus, D381).
import "@/nodes/actions";
import "@/gpu/actions";
// A service that runs a model as an AI provider (service.assistant, D381).
import "@/settings/ai/from-service";
// Your other Kild instances (nav.instances, instances.add; D377).
import "@/peers/actions";
import "@/mcp/actions";
// The component index (nav.componentIndex, components.updates; D362).
import "@/components/index/actions";
// Themes (theme.*: dark, light, high contrast, match system, toggle).
import "@/theme/actions";
import "@/assistant/actions";
import "@/coding/actions";
// Open a function in VS Code for the Web (function.openEditor, D122).
import "@/functions/editor-actions";

const needEnv = (c: ActionCtx) => (c.projectId && c.envId ? false : "Open a project first");

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

type ProjectList = { projects: Project[]; environments: Environment[] };
const projectOf = (id?: string) => queryClient.getQueryData<ProjectList>(qk.projects)?.projects.find((p) => p.id === id);
const ownerReason = () => (queryClient.getQueryData<Session | null>(qk.session)?.user.role === "owner" ? false : "Only the instance owner can do this");

/**
 * Deletes a project after a typed-name confirmation (GitHub's "type the repository
 * name" pattern). Its data key goes too (crypto-shred), so the copy says that
 * secrets in backups can never be read again.
 */
async function deleteProject(id: string) {
  const data = queryClient.getQueryData<ProjectList>(qk.projects);
  const project = data?.projects.find((p) => p.id === id);
  if (!project) return;
  const envs = data!.environments.filter((e) => e.projectId === id);
  const ok = await confirm({
    title: `Delete “${project.name}”?`,
    body: `This deletes ${envs.length === 1 ? "its environment" : `its ${envs.length} environments`} with every service, volume, variable and deployment in them, and the project's data key. Without that key its stored secrets can never be decrypted again, not even from backups. This can't be undone.`,
    confirmLabel: "Delete project",
    danger: true,
    typeToConfirm: project.name,
  });
  if (!ok) return;
  try {
    await api.deleteProject(id, project.name);
  } catch (err) {
    toast({ title: `Couldn't delete “${project.name}”`, description: errText(err), tone: "danger" });
    return;
  }
  queryClient.setQueryData<ProjectList>(qk.projects, (d) => d && { projects: d.projects.filter((p) => p.id !== id), environments: d.environments.filter((e) => e.projectId !== id) });
  // Leave the deleted project before its queries go, so nothing refetches a 404.
  if (router.state.location.pathname.startsWith(`/p/${id}/`)) await router.navigate({ to: "/" });
  for (const e of envs) queryClient.removeQueries({ queryKey: qk.env(e.id) });
  void queryClient.invalidateQueries({ queryKey: qk.projects });
  toast({ title: `Deleted “${project.name}”`, description: "Its data key is gone with it.", tone: "success" });
}

/** Renames or restyles a project; the list updates at once and rolls back if the server refuses. */
export async function patchProject(id: string, patch: { name?: string; icon?: Icon }): Promise<boolean> {
  const before = queryClient.getQueryData<ProjectList>(qk.projects);
  const set = (p: Partial<Project>) => queryClient.setQueryData<ProjectList>(qk.projects, (d) => d && { ...d, projects: d.projects.map((x) => (x.id === id ? { ...x, ...p } : x)) });
  set(patch);
  try {
    set(await api.updateProject(id, patch));
    return true;
  } catch (err) {
    if (before) queryClient.setQueryData(qk.projects, before);
    toast({ title: patch.name ? "Couldn't rename the project" : "Couldn't change the icon", description: errText(err), tone: "danger" });
    return false;
  }
}

/** Runs undo or redo and says what happened in one small toast, updated in place on repeat presses. */
async function step(kind: "undo" | "redo") {
  const label = (kind === "undo" ? peekUndo() : peekRedo())?.label ?? "";
  try {
    const e = await (kind === "undo" ? undo() : redo());
    if (!e) return;
    const again = kind === "undo" ? e.redo && { label: "Redo", onClick: () => void step("redo") } : { label: "Undo", onClick: () => void step("undo") };
    toast({ id: "undo-feedback", title: `${kind === "undo" ? "Undid" : "Redid"} “${e.label}”`, action: again || undefined, duration: getSetting("ui.undo.toast_duration") });
  } catch (err) {
    toast({ id: "undo-feedback", tone: "danger", title: `Couldn't ${kind} “${label}”`, description: errText(err) });
  }
}

// ⌘Z inside a text field is the field's own undo: the disabled reason makes hotkeys let the key through.
const undoReason = () => (typingNow() ? "Editing text" : canUndo() ? false : "Nothing to undo");
const redoReason = () => (typingNow() ? "Editing text" : canRedo() ? false : "Nothing to redo");
const redoTitle = () => (peekRedo() ? `Redo “${peekRedo()!.label}”` : "Redo");

registerActions([
  {
    id: "edit.undo",
    title: () => (peekUndo() ? `Undo “${peekUndo()!.label}”` : "Undo"),
    group: "Edit",
    icon: Undo2,
    get shortcut() {
      return bindingOf("ui.shortcuts.undo");
    },
    disabled: undoReason,
    run: () => step("undo"),
  },
  {
    id: "edit.redo",
    title: redoTitle,
    group: "Edit",
    icon: Redo2,
    get shortcut() {
      return bindingOf("ui.shortcuts.redo");
    },
    also: isMac ? [] : ["ui.shortcuts.redo_alt"], // Ctrl+Y, the classic Windows redo
    disabled: redoReason,
    run: () => step("redo"),
  },
  { id: "view.palette", title: "Command palette", group: "View", icon: Command, shortcut: ["mod", "k"], toggle: true, run: () => toggleOverlay("palette") },
  { id: "view.shortcuts", title: "Keyboard shortcuts", group: "View", icon: Keyboard, shortcut: ["?"], toggle: true, run: () => toggleOverlay("shortcuts") },
  {
    id: "nav.canvas",
    title: "Go to canvas",
    group: "Navigate",
    icon: Grip,
    shortcut: ["g", "c"],
    also: ["ui.shortcuts.canvas"],
    disabled: needEnv,
    run: (c) => void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: c.projectId!, envId: c.envId! } }),
  },
  {
    id: "nav.metrics",
    title: "Go to metrics",
    group: "Navigate",
    icon: ChartSpline,
    shortcut: ["g", "m"],
    also: ["ui.shortcuts.metrics"],
    disabled: needEnv,
    run: (c) => void router.navigate({ to: "/p/$projectId/e/$envId/metrics", params: { projectId: c.projectId!, envId: c.envId! } }),
  },
  {
    id: "nav.monitors",
    title: "Go to monitors",
    group: "Navigate",
    icon: BellRing,
    shortcut: ["g", "a"],
    keywords: ["alerts", "uptime", "alerting"],
    disabled: needEnv,
    run: (c) => void router.navigate({ to: "/p/$projectId/monitors", params: { projectId: c.projectId! }, search: { env: c.envId } }),
  },
  { id: "nav.settings", title: "Open settings", group: "Navigate", icon: Settings, shortcut: ["mod", ","], also: [["g", "s"], "ui.shortcuts.settings"], run: () => void router.navigate({ to: "/settings" }) },
  { id: "nav.components", title: "Go to components", group: "Navigate", icon: Box, shortcut: ["g", "o"], run: () => void router.navigate({ to: "/components" }) },
  { id: "nav.doctor", title: "Open doctor", group: "Navigate", icon: Stethoscope, keywords: ["health", "diagnostics", "checks", "dns", "bundle"], run: () => void router.navigate({ to: "/doctor" }) },
  {
    id: "nav.sandboxes",
    title: "Go to sandboxes",
    group: "Navigate",
    icon: Boxes,
    shortcut: ["g", "x"],
    also: ["ui.shortcuts.sandboxes"],
    keywords: ["sandbox", "exec", "code", "agent"],
    disabled: needEnv,
    run: (c) => void router.navigate({ to: "/p/$projectId/e/$envId/sandboxes", params: { projectId: c.projectId!, envId: c.envId! } }),
  },
  { id: "project.new", title: "New project", group: "Project", icon: Plus, keywords: ["create"], run: () => void router.navigate({ to: "/new" }) },
  {
    id: "project.rename",
    title: "Rename project…",
    group: "Project",
    icon: Pencil,
    keywords: ["name"],
    disabled: (c) => (projectOf(c.projectId) ? false : "Open a project first"),
    run: () => signal("project.rename"),
  },
  {
    id: "project.icon",
    title: "Edit project icon…",
    group: "Project",
    icon: Smile,
    keywords: ["emoji", "logo", "colour", "color"],
    disabled: (c) => (projectOf(c.projectId) ? false : "Open a project first"),
    run: () => signal("project.icon"),
  },
  {
    id: "project.delete",
    title: (c) => (projectOf(c.projectId) ? `Delete project “${projectOf(c.projectId)!.name}”…` : "Delete project…"),
    group: "Project",
    icon: Trash2,
    danger: true,
    keywords: ["remove", "destroy"],
    disabled: (c) => (projectOf(c.projectId) ? false : "Open a project first"),
    run: (c) => deleteProject(c.projectId!),
  },
  {
    id: "security.recoveryKey",
    title: "Download recovery key again…",
    group: "Security",
    icon: KeyRound,
    keywords: ["master key", "backup", "secrets", "encryption"],
    disabled: ownerReason,
    run: () => openRecoveryKey(),
  },
  {
    id: "security.rotateMasterKey",
    title: "Rotate master key…",
    group: "Security",
    icon: RefreshCw,
    danger: true,
    keywords: ["recovery key", "secrets", "encryption", "rekey"],
    disabled: ownerReason,
    run: () => rotateMasterKey(),
  },
  {
    id: "project.next",
    title: "Next project",
    group: "Project",
    icon: ArrowLeftRight,
    get shortcut() {
      return bindingOf("ui.shortcuts.next_project");
    },
    keywords: ["switch"],
    disabled: noSwitch("project"),
    run: () => stepTo("project", 1),
  },
  {
    id: "project.prev",
    title: "Previous project",
    group: "Project",
    icon: ArrowLeftRight,
    get shortcut() {
      return bindingOf("ui.shortcuts.previous_project");
    },
    keywords: ["switch"],
    disabled: noSwitch("project"),
    run: () => stepTo("project", -1),
  },
  { id: "env.next", title: "Next environment", group: "Project", icon: ArrowLeftRight, shortcut: ["alt", "]"], also: ["ui.shortcuts.next_environment"], keywords: ["switch"], disabled: noSwitch("environment"), run: () => stepTo("environment", 1) },
  { id: "env.prev", title: "Previous environment", group: "Project", icon: ArrowLeftRight, shortcut: ["alt", "["], also: ["ui.shortcuts.previous_environment"], keywords: ["switch"], disabled: noSwitch("environment"), run: () => stepTo("environment", -1) },
  {
    id: "view.copyLink",
    title: "Copy link to this view",
    group: "View",
    icon: Link2,
    shortcut: ["mod", "shift", "c"],
    run: async () => {
      try {
        await navigator.clipboard.writeText(location.href);
        toast({ title: "Link copied", description: "It opens this exact view, selection and zoom included.", tone: "success" });
      } catch {
        toast({ title: "Couldn't copy the link", description: "The browser blocked clipboard access. Allow it for this site, or copy the address from the address bar.", tone: "danger" });
      }
    },
  },
  {
    id: "session.signOut",
    title: "Sign out",
    group: "Account",
    icon: LogOut,
    run: async () => {
      if (!(await confirm({ title: "Sign out?", body: "Staged changes stay saved on the server.", confirmLabel: "Sign out" }))) return;
      setOverlay(null);
      await api.signOut();
      queryClient.clear();
      void router.navigate({ to: "/signin" });
    },
  },
]);
