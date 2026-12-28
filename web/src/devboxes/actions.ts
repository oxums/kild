// Dev box operations shared by the context menus, the card and header
// buttons, the keyboard and the palette (nav.devboxes, devboxes.new): each
// confirms what is dangerous, updates the cache from the answer and explains
// failures with the server's what/why/fix.
import { Code2, Copy, Hammer, KeyRound, Laptop, Play, Plus, Square, SquareTerminal, Trash2, UserRoundPlus } from "lucide-react";
import { createElement } from "react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { errText } from "@/traces/http";
import { confirmHere, mustConfirm } from "@/peers/signin/again";
import { copy } from "@/sandboxes/actions";
import { BackendMessage } from "@/sandboxes/BackendMessage";
import { messageParts } from "@/sandboxes/logic";
import { openSandboxSsh } from "@/sandboxes/SandboxSsh";
import { shellApi } from "@/shell-tab/api";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { guideAction, toast } from "@/ui/toast";
import { devboxesApi, type Devbox } from "./api";
import { busy, can, portHint } from "./logic";
import { dropDevbox, putDevbox, qks } from "./queries";

export type Me = { id: string; manager: boolean };

/**
 * Opens one of its ports in a new tab, its browser editor when none is named.
 * The window opens inside the click (popup blockers allow only that), then goes
 * to the owner's openUrl, fetched when the list's copy has none (only GET
 * /v1/devboxes/{id} carries it, and not before the password of core/api/lasting.go).
 */
export async function openPort(b: Devbox, port?: number) {
  if (mustConfirm() && !(await confirmHere())) return;
  const w = window.open("", "_blank");
  if (w) w.opener = null;
  const find = (x: Devbox) => x.ports?.find((p) => (port ? p.port === port : p.editor));
  try {
    let at = find(b);
    // The copy here may be a while old: ask again before saying the editor is not there.
    if (!at?.openUrl || at.state !== "ready") at = find((await devboxesApi.get(b.id)).devbox);
    if (!at?.openUrl) throw new Error(port ? "It has no address yet. Try again in a moment, or Rebuild it if setup failed." : "Its editor has no address yet. Wait until its setup log says the editor started, or Rebuild it if setup failed.");
    if (at.state === "not_listening") throw new Error(at.message || portHint(at.state, at.port));
    if (w) w.location.href = at.openUrl;
    else window.open(at.openUrl, "_blank", "noopener");
  } catch (e) {
    w?.close();
    toast({ title: port ? `Couldn't open port ${port} of ${b.name}` : `Couldn't open ${b.name}'s editor`, description: errText(e), tone: "danger", action: guideAction(e) });
  }
}
export const openEditor = (b: Devbox) => openPort(b);

/** Copies the gateway's ssh command for it (GET /v1/ssh?resourceId=). Its own id, not its sandbox's: a rebuild keeps it. */
export async function copySsh(b: Devbox) {
  try {
    const info = await shellApi.ssh(b.id);
    if (!info.command) {
      toast({
        title: "No SSH command",
        description: info.error ?? (info.enabled ? "The SSH gateway isn't listening yet. Try again in a moment." : "The SSH gateway is off. An admin turns it on in Settings → Config (sshgw.enabled)."),
        tone: "danger",
      });
      return;
    }
    copy(info.command, "SSH command");
  } catch (e) {
    toast({ title: "Couldn't get the SSH command", description: errText(e), tone: "danger", action: guideAction(e) });
  }
}

export async function startDevbox(b: Devbox) {
  await toast.promise(devboxesApi.start(b.id), {
    loading: `Starting ${b.name}…`,
    success: (x) => (putDevbox(x), { title: `${b.name} is starting`, description: x.notice || "It picks up where it stopped: memory and files." }),
    error: `Couldn't start ${b.name}`,
  });
}

export async function stopDevbox(b: Devbox, me: Me) {
  if (b.ownerId !== me.id) {
    const ok = await confirm({
      title: `Stop someone's dev box ${b.name}?`,
      body: "It belongs to someone else, who may be working in it right now. Its memory and files are kept; its owner starts it again.",
      confirmLabel: "Stop it",
      danger: true,
    });
    if (!ok) return;
  }
  try {
    await toast.promise(devboxesApi.stop(b.id), {
      loading: `Stopping ${b.name}…`,
      success: (x) => (putDevbox(x), { title: `${b.name} is stopping`, description: "Its memory and files are kept, and it no longer counts as running. Start picks up where it left off." }),
      error: `Couldn't stop ${b.name}`,
    });
  } catch (e) {
    // It keeps running, but its "stopping" event was here already and took the idle countdown with it.
    void queryClient.invalidateQueries({ queryKey: qks.list(b.projectId) });
    throw e;
  }
}

export async function rebuildDevbox(b: Devbox) {
  const failed = b.state === "setup_failed" || b.state === "failed";
  // Without a volume its files are only in the sandbox a rebuild replaces.
  const lost = !b.volumeDriver;
  if (!failed || lost) {
    const ok = await confirm({
      title: lost ? `Rebuild ${b.name} and lose its files?` : `Rebuild ${b.name}?`,
      body: lost
        ? `Its environment has no volume driver, so its files are only in its sandbox, and a rebuild makes a new one. Everything not pushed to ${b.repository} is lost. To keep files from the next dev box on, add a volume driver in Settings → Components.`
        : "It is set up again from its devcontainer.json in a new sandbox. Files under /workspaces stay; running processes, open terminals and anything installed outside /workspaces are gone.",
      confirmLabel: "Rebuild",
      danger: true,
      hold: lost,
    });
    if (!ok) return;
  }
  await toast.promise(devboxesApi.rebuild(b.id), {
    loading: `Rebuilding ${b.name}…`,
    success: (x) => (putDevbox(x), { title: `Rebuilding ${b.name}`, description: "Its setup log shows each step." }),
    error: `Couldn't rebuild ${b.name}`,
  });
}

export async function deleteDevbox(b: Devbox): Promise<boolean> {
  const ok = await confirm({
    title: `Delete dev box ${b.name}?`,
    body: `${b.name}, its sandbox and its volume are deleted for good. Every file in it is lost, with uncommitted changes and commits you have not pushed to ${b.repository}.`,
    confirmLabel: "Delete dev box",
    danger: true,
    hold: busy(b.state) || b.state === "running",
  });
  if (!ok) return false;
  try {
    await toast.promise(devboxesApi.remove(b.id), {
      loading: `Deleting ${b.name}…`,
      success: () => (dropDevbox(b.projectId, b.id), { title: `${b.name} deleted` }),
      error: `Couldn't delete ${b.name}`,
    });
  } catch (e) {
    // Its sandbox or volume could not be deleted (delete_failed): offer to forget it.
    if (e instanceof ApiError && e.code === "delete_failed") return removeAnyway(b, e.detail ?? e.message);
    throw e;
  }
  return true;
}

/** Forgets a dev box that cannot be deleted, after saying what stays on its machine. The same offer as a sandbox's. */
async function removeAnyway(b: Devbox, why: string): Promise<boolean> {
  const where = b.nodeName ? `on node ${b.nodeName}` : "on the server";
  const ok = await confirm({
    title: `Remove ${b.name} from Kild anyway?`,
    body: createElement(BackendMessage, { lead: `Its sandbox or its volume could not be deleted. Kild forgets the dev box; whatever is left of it stays ${where} until you remove it there.`, text: why }),
    confirmLabel: "Remove anyway",
    danger: true,
    hold: true,
  });
  if (!ok) return false;
  const commands = messageParts(why)
    .filter((p) => p.command)
    .map((p) => p.text)
    .join("\n");
  await toast.promise(devboxesApi.remove(b.id, true), {
    loading: `Removing ${b.name}…`,
    success: () => (
      dropDevbox(b.projectId, b.id),
      {
        title: `${b.name} removed from Kild`,
        description: `What could not be deleted is still ${where}.`,
        action: commands ? { label: "Copy cleanup commands", onClick: () => copy(commands, "Cleanup commands") } : undefined,
      }
    ),
    error: `Couldn't remove ${b.name}`,
  });
  return true;
}

/** The dev box's context menu: the primary actions first, each also a button on its card or detail. */
export function devboxMenu(b: Devbox, me: Me, openShell: () => void, onGone?: () => void): MenuEntry[] {
  const c = can(b, me);
  const swallow = () => {};
  return [
    { kind: "item", label: "Open in browser IDE", icon: Code2, shortcut: ["o"], disabled: c.open, onSelect: () => void openEditor(b) },
    { kind: "item", label: "Open shell", icon: SquareTerminal, shortcut: ["t"], disabled: c.shell, onSelect: openShell },
    { kind: "item", label: "Copy SSH command", icon: Copy, disabled: c.ssh, onSelect: () => void copySsh(b) },
    { kind: "item", label: "SSH, VS Code and JetBrains…", icon: KeyRound, disabled: c.ssh, onSelect: () => openSandboxSsh(b.id) },
    { kind: "item", label: "Share terminal…", icon: UserRoundPlus, disabled: "A dev box holds its owner's own sign-ins, so a guest can't be let in. Share a service or a sandbox instead.", onSelect: () => {} },
    { kind: "separator" },
    b.state === "stopped"
      ? { kind: "item", label: "Start", icon: Play, shortcut: ["s"], disabled: c.start, onSelect: () => void startDevbox(b).catch(swallow) }
      : { kind: "item", label: "Stop", icon: Square, shortcut: ["s"], disabled: c.stop, onSelect: () => void stopDevbox(b, me).catch(swallow) },
    { kind: "item", label: (b.state === "setup_failed" || b.state === "failed") && b.volumeDriver ? "Retry setup" : "Rebuild…", icon: Hammer, shortcut: ["r"], disabled: c.rebuild, onSelect: () => void rebuildDevbox(b).catch(swallow) },
    { kind: "separator" },
    { kind: "item", label: "Copy repository", icon: Copy, onSelect: () => copy(b.branch ? `${b.repository}@${b.branch}` : b.repository, "Repository") },
    { kind: "item", label: "Copy ID", icon: Copy, onSelect: () => copy(b.id, "Dev box ID") },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, shortcut: ["mod", "backspace"], disabled: c.delete, onSelect: () => void deleteDevbox(b).then((gone) => gone && onGone?.(), swallow) },
  ];
}

const needProject = (c: ActionCtx) => (c.projectId ? false : "Open a project first");

registerActions([
  {
    id: "nav.devboxes",
    title: "Go to dev boxes",
    group: "Navigate",
    icon: Laptop,
    shortcut: ["g", "b"],
    keywords: ["devbox", "dev box", "codespace", "devcontainer", "dev container", "ide", "editor", "vscode", "jetbrains", "ssh", "environment", "prebuild"],
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/devboxes", params: { projectId: c.projectId! } }),
  },
  {
    id: "devboxes.new",
    title: "New dev box…",
    group: "Dev boxes",
    icon: Plus,
    keywords: ["devbox", "dev box", "codespace", "devcontainer", "create"],
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/devboxes", params: { projectId: c.projectId! }, search: { new: true } }),
  },
  {
    id: "devboxes.git_credentials",
    title: "Git credentials…",
    group: "Dev boxes",
    icon: KeyRound,
    keywords: ["git", "push", "token", "personal access token", "pat", "credential", "github", "gitlab", "forgejo", "devbox", "dev box"],
    disabled: needProject,
    run: (c) => void router.navigate({ to: "/p/$projectId/devboxes", params: { projectId: c.projectId! }, search: { git: true } }),
  },
]);
