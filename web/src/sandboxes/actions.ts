// Sandbox operations shared by the context menus, the toolbar and the
// keyboard: each confirms what is dangerous, updates the cache from the
// answer and explains failures with the server's what/why/fix.
import { Camera, Clock, Copy, FolderSync, Hand, HeartPulse, Infinity as Forever, KeyRound, Pause, Play, Plug, SquareTerminal, TerminalSquare, Trash2, UserRoundPlus } from "lucide-react";
import { createElement } from "react";
import { ApiError } from "@/api/api";
import { getSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { sandboxesApi, type Sandbox, type SandboxSnapshot } from "./api";
import { BackendMessage } from "./BackendMessage";
import { addedLabel, can, filesRemain, messageParts, minutesLabel, parseMinutes } from "./logic";
import { dropSandbox, dropSnapshot, putSandbox, putSnapshot } from "./queries";
import { openSandboxSsh } from "./SandboxSsh";
import { openTermShare } from "@/termshare/store";

export async function pauseSandbox(s: Sandbox) {
  await toast.promise(sandboxesApi.pause(s.id), {
    loading: `Pausing ${s.name}…`,
    success: (x) => (putSandbox(s.environmentId, x), { title: `${s.name} is paused`, description: "Its memory and files are saved; nothing runs. Resume brings it back where it was." }),
    error: `Couldn't pause ${s.name}`,
  });
}

export async function resumeSandbox(s: Sandbox) {
  await toast.promise(sandboxesApi.resume(s.id), {
    loading: `Resuming ${s.name}…`,
    success: (x) => (putSandbox(s.environmentId, x), { title: `${s.name} is running again` }),
    // An offer, not the next dialog: with ui.danger.skip_confirm on, that one would answer itself.
    error: (e) => ({
      title: `Couldn't resume ${s.name}`,
      ...(e instanceof ApiError && filesRemain(e.detail) && { duration: Infinity, action: { label: "Resume without its memory…", onClick: () => void resumeFiles(s).catch(() => {}) } }),
    }),
  });
}

/** Only backends with warm starts say where a sandbox started from, and only those can start from its files alone. */
export const canResumeFiles = (s: Sandbox) => s.state === "paused" && !!s.startedFrom;

/** Starts a paused sandbox anew on its files, for memory that cannot go on (the machine got another kernel). */
export async function resumeFiles(s: Sandbox) {
  const ok = await confirm({
    title: `Resume ${s.name} without its memory?`,
    body: "Its files are kept. Its programs start from the beginning, and what they had only in memory is lost for good. Use this when its memory cannot go on, such as after the machine got another kernel.",
    confirmLabel: "Resume without memory",
    danger: true,
  });
  if (!ok) return;
  await toast.promise(sandboxesApi.resume(s.id, undefined, true), {
    loading: `Starting ${s.name} from its files…`,
    success: (x) => (putSandbox(s.environmentId, x), { title: `${s.name} is running again`, description: "Its files are as they were; its programs started anew." }),
    error: `Couldn't start ${s.name} from its files`,
  });
}

/** Adds extra time (D151): used up before the base, never refilled; sandbox.extra_max caps it and the toast says so. */
export async function addSandboxTime(s: Sandbox, minutes: number) {
  await toast.promise(sandboxesApi.addTime(s.id, minutes * 60), {
    loading: `Adding ${minutesLabel(minutes)}…`,
    success: (x) => (putSandbox(s.environmentId, x.sandbox), { title: addedLabel(x, minutes), tone: x.clipped ? "info" : "success" }),
    error: "Couldn't add time",
  });
}

/** Refills its base time; added time stays. */
export async function keepAliveSandbox(s: Sandbox) {
  await toast.promise(sandboxesApi.keepAlive(s.id), {
    loading: "Keeping it alive…",
    success: (x) => (putSandbox(s.environmentId, x), { title: `${s.name} has its full base time again` }),
    error: "Couldn't keep it alive",
  });
}

/** Holds its time, or releases the hold. */
export async function toggleHold(s: Sandbox) {
  const held = s.timer?.holdEndsAt != null;
  await toast.promise(held ? sandboxesApi.release(s.id) : sandboxesApi.hold(s.id), {
    loading: held ? "Releasing the hold…" : "Holding its time…",
    success: (x) => (
      putSandbox(s.environmentId, x),
      held
        ? { title: `${s.name}'s time runs down again` }
        : { title: `${s.name}'s time is held`, description: `Nothing runs down until you release it, or after ${minutesLabel(Math.round((x.timer?.holdIdleMs ?? 3_600_000) / 60_000))} without requests (sandbox.hold_idle).` }
    ),
    error: held ? "Couldn't release the hold" : "Couldn't hold its time",
  });
}

/** Switches Run forever: no timeout ends it. Off, its time starts again from full. */
export async function setForever(s: Sandbox, on: boolean) {
  await toast.promise(sandboxesApi.runForever(s.id, on), {
    loading: on ? "Switching its timeout off…" : "Giving its timeout back…",
    success: (x) => (putSandbox(s.environmentId, x), { title: on ? `${s.name} runs until you delete it` : `${s.name} has its timeout again` }),
    error: on ? "Couldn't switch Run forever on" : "Couldn't switch Run forever off",
  });
}

/** The switch as a menu row. */
export const foreverEntry = (s: Sandbox): MenuEntry => ({
  kind: "item",
  label: "Run forever",
  icon: Forever,
  checked: s.runForever,
  disabled: can(s).forever,
  onSelect: () => void setForever(s, !s.runForever).catch(() => {}),
});

export async function snapshotSandbox(s: Sandbox): Promise<SandboxSnapshot | undefined> {
  try {
    return await toast.promise(sandboxesApi.snapshot(s.id), {
      loading: `Snapshotting ${s.name}…`,
      success: (x) => (putSnapshot(s.environmentId, x), { title: `Snapshot ${x.name} saved`, description: "Start a new sandbox from it in New sandbox → From snapshot." }),
      error: `Couldn't snapshot ${s.name}`,
    });
  } catch {
    return undefined;
  }
}

export async function deleteSandbox(s: Sandbox): Promise<boolean> {
  // On a node that was removed without stopping it: there is nothing left here to delete.
  const lost = s.state === "lost";
  const ok = await confirm({
    title: lost ? `Forget ${s.name}?` : `Delete ${s.name}?`,
    body: lost
      ? "This only takes it off the list. If its machine still exists, the sandbox may still run there: clean it up on that machine with sudo kild agent leave."
      : "It stops at once and its files and saved state are deleted for good. Its snapshots stay.",
    confirmLabel: lost ? "Forget sandbox" : "Delete sandbox",
    danger: true,
    hold: s.state === "running" || s.state === "paused",
  });
  if (!ok) return false;
  try {
    await toast.promise(sandboxesApi.remove(s.id), {
      loading: `${lost ? "Forgetting" : "Deleting"} ${s.name}…`,
      success: () => (dropSandbox(s.environmentId, s.id), { title: `${s.name} ${lost ? "forgotten" : "deleted"}` }),
      error: `Couldn't ${lost ? "forget" : "delete"} ${s.name}`,
    });
  } catch (e) {
    // Its backend could not delete it (delete_failed): offer to forget it.
    if (e instanceof ApiError && e.code === "delete_failed") return removeAnyway(s, e.detail ?? e.message);
    throw e;
  }
  return true;
}

/** Forgets a sandbox its backend cannot delete, after saying what stays on the host and how to remove it there. */
async function removeAnyway(s: Sandbox, why: string): Promise<boolean> {
  const ok = await confirm({
    title: `Remove ${s.name} from Kild anyway?`,
    body: createElement(BackendMessage, { lead: "Its backend could not delete it. Kild forgets the sandbox; whatever is left of it stays on the host until you remove it there.", text: why }),
    confirmLabel: "Remove anyway",
    danger: true,
    hold: true,
  });
  if (!ok) return false;
  const commands = messageParts(why)
    .filter((p) => p.command)
    .map((p) => p.text)
    .join("\n");
  await toast.promise(sandboxesApi.remove(s.id, true), {
    loading: `Removing ${s.name}…`,
    success: () => (
      dropSandbox(s.environmentId, s.id),
      {
        title: `${s.name} removed from Kild`,
        description: "What its backend could not delete is still on the host.",
        action: commands ? { label: "Copy cleanup commands", onClick: () => copy(commands, "Cleanup commands") } : undefined,
      }
    ),
    error: `Couldn't remove ${s.name}`,
  });
  return true;
}

export async function deleteSnapshot(s: SandboxSnapshot) {
  const ok = await confirm(
    s.lost
      ? { title: `Forget snapshot ${s.name}?`, body: "It is on a node that was removed. This only takes it off the list.", confirmLabel: "Forget snapshot", danger: true }
      : { title: `Delete snapshot ${s.name}?`, body: "Its saved memory and files are deleted for good. Sandboxes started from it keep running.", confirmLabel: "Delete snapshot", danger: true },
  );
  if (!ok) return;
  await toast.promise(sandboxesApi.removeSnapshot(s.id), {
    loading: "Deleting the snapshot…",
    success: () => (dropSnapshot(s.environmentId, s.id), { title: `Snapshot ${s.name} deleted` }),
    error: "Couldn't delete the snapshot",
  });
}

/** The context menu of a snapshot (its row in the list and the empty page's card). */
export function snapshotMenu(x: SandboxSnapshot, start: () => void): MenuEntry[] {
  return [
    { kind: "item", label: "New sandbox from it…", icon: Play, disabled: x.lost ? "Its node was removed, and the snapshot with it" : false, onSelect: start },
    { kind: "item", label: "Copy ID", icon: Copy, onSelect: () => copy(x.id, "Snapshot ID") },
    { kind: "item", label: "Copy image", icon: Copy, onSelect: () => copy(x.image, "Image") },
    {
      kind: "item",
      label: "Copy digest",
      icon: Copy,
      disabled: x.imageDigest ? false : "Not known: this snapshot was saved before Kild kept its image digest",
      onSelect: () => x.imageDigest && copy(x.imageDigest, "Image digest"),
    },
    { kind: "separator" },
    { kind: "item", label: x.lost ? "Forget…" : "Delete…", icon: Trash2, danger: true, onSelect: () => void deleteSnapshot(x).catch(() => {}) },
  ];
}

export const copy = (text: string, what: string) =>
  void navigator.clipboard?.writeText(text).then(
    () => toast({ title: `${what} copied`, description: text, tone: "success" }),
    () => toast({ title: "Couldn't copy", description: "The browser blocked clipboard access. Allow it for this site in the address bar's site settings.", tone: "danger" }),
  );

/** Invites a guest into its terminal (D402). */
export const shareSandbox = (s: Sandbox) => openTermShare({ envId: s.environmentId, resourceId: s.id, name: s.name });

/** The context menu of a sandbox: the primary actions first. */
export function sandboxMenu(s: Sandbox, open: (tab: "terminal" | "run" | "info" | "ports") => void): MenuEntry[] {
  if (s.state === "lost")
    return [
      { kind: "item", label: "Copy ID", icon: Copy, onSelect: () => copy(s.id, "Sandbox ID") },
      { kind: "separator" },
      { kind: "item", label: "Forget…", icon: Trash2, danger: true, onSelect: () => void deleteSandbox(s).catch(() => {}) },
    ];
  const c = can(s);
  const extend = parseMinutes(getSetting("ui.sandboxes.extend_minutes"));
  return [
    { kind: "item", label: "Open terminal", icon: SquareTerminal, disabled: c.exec, onSelect: () => open("terminal") },
    { kind: "item", label: "Run a command…", icon: TerminalSquare, disabled: c.exec, onSelect: () => open("run") },
    { kind: "item", label: s.ports?.length ? `Ports (${s.ports.length} exposed)…` : "Expose a port…", icon: Plug, onSelect: () => open("ports") },
    { kind: "item", label: "Connect via SSH…", icon: KeyRound, onSelect: () => openSandboxSsh(s.id, () => shareSandbox(s)) },
    { kind: "item", label: "Share terminal…", icon: UserRoundPlus, disabled: c.exec, onSelect: () => shareSandbox(s) },
    { kind: "separator" },
    s.state === "paused"
      ? { kind: "item", label: "Resume", icon: Play, onSelect: () => void resumeSandbox(s).catch(() => {}) }
      : { kind: "item", label: "Pause", icon: Pause, disabled: c.pause, onSelect: () => void pauseSandbox(s).catch(() => {}) },
    ...(canResumeFiles(s) ? [{ kind: "item", label: "Resume without its memory…", icon: FolderSync, onSelect: () => void resumeFiles(s).catch(() => {}) } satisfies MenuEntry] : []),
    { kind: "item", label: "Snapshot", icon: Camera, disabled: c.snapshot, onSelect: () => void snapshotSandbox(s) },
    { kind: "item", label: "Keep alive", icon: HeartPulse, disabled: c.extend, onSelect: () => void keepAliveSandbox(s).catch(() => {}) },
    {
      kind: "submenu",
      label: "Add time",
      icon: Clock,
      disabled: c.extend || (extend.length ? false : "No choices in ui.sandboxes.extend_minutes"),
      items: extend.map((m): MenuEntry => ({ kind: "item", label: `Add ${minutesLabel(m)}`, onSelect: () => void addSandboxTime(s, m).catch(() => {}) })),
    },
    { kind: "item", label: s.timer?.holdEndsAt ? "Release hold" : "Hold time", icon: Hand, disabled: c.extend, onSelect: () => void toggleHold(s).catch(() => {}) },
    foreverEntry(s),
    { kind: "separator" },
    { kind: "item", label: "Copy ID", icon: Copy, onSelect: () => copy(s.id, "Sandbox ID") },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void deleteSandbox(s).catch(() => {}) },
  ];
}
