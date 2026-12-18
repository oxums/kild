// Sandbox operations shared by the context menus, the toolbar and the
// keyboard: each confirms what is dangerous, updates the cache from the
// answer and explains failures with the server's what/why/fix.
import { Camera, Clock, Copy, KeyRound, Pause, Play, Plug, SquareTerminal, TerminalSquare, Trash2 } from "lucide-react";
import { getSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { sandboxesApi, type Sandbox, type SandboxSnapshot } from "./api";
import { can, minutesLabel, parseMinutes } from "./logic";
import { dropSandbox, dropSnapshot, putSandbox, putSnapshot } from "./queries";
import { openSandboxSsh } from "./SandboxSsh";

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
    error: `Couldn't resume ${s.name}`,
  });
}

export async function extendSandbox(s: Sandbox, minutes: number) {
  await toast.promise(sandboxesApi.setTimeout(s.id, minutes * 60), {
    loading: "Setting the timeout…",
    success: (x) => (putSandbox(s.environmentId, x), { title: `${s.name} now times out in ${minutesLabel(minutes)}` }),
    error: "Couldn't set the timeout",
  });
}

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
  const ok = await confirm({
    title: `Delete ${s.name}?`,
    body: "It stops at once and its files and saved state are deleted for good. Its snapshots stay.",
    confirmLabel: "Delete sandbox",
    danger: true,
    hold: s.state === "running" || s.state === "paused",
  });
  if (!ok) return false;
  await toast.promise(sandboxesApi.remove(s.id), {
    loading: `Deleting ${s.name}…`,
    success: () => (dropSandbox(s.environmentId, s.id), { title: `${s.name} deleted` }),
    error: `Couldn't delete ${s.name}`,
  });
  return true;
}

export async function deleteSnapshot(s: SandboxSnapshot) {
  const ok = await confirm({ title: `Delete snapshot ${s.name}?`, body: "Its saved memory and files are deleted for good. Sandboxes started from it keep running.", confirmLabel: "Delete snapshot", danger: true });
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
    { kind: "item", label: "New sandbox from it…", icon: Play, onSelect: start },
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
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void deleteSnapshot(x).catch(() => {}) },
  ];
}

export const copy = (text: string, what: string) =>
  void navigator.clipboard?.writeText(text).then(
    () => toast({ title: `${what} copied`, description: text, tone: "success" }),
    () => toast({ title: "Couldn't copy", description: "The browser blocked clipboard access. Allow it for this site in the address bar's site settings.", tone: "danger" }),
  );

/** The context menu of a sandbox: the primary actions first. */
export function sandboxMenu(s: Sandbox, open: (tab: "terminal" | "run" | "info" | "ports") => void): MenuEntry[] {
  const c = can(s);
  const extend = parseMinutes(getSetting("ui.sandboxes.extend_minutes"));
  return [
    { kind: "item", label: "Open terminal", icon: SquareTerminal, disabled: c.exec, onSelect: () => open("terminal") },
    { kind: "item", label: "Run a command…", icon: TerminalSquare, disabled: c.exec, onSelect: () => open("run") },
    { kind: "item", label: s.ports?.length ? `Ports (${s.ports.length} exposed)…` : "Expose a port…", icon: Plug, onSelect: () => open("ports") },
    { kind: "item", label: "Connect via SSH…", icon: KeyRound, onSelect: () => openSandboxSsh(s.id) },
    { kind: "separator" },
    s.state === "paused"
      ? { kind: "item", label: "Resume", icon: Play, onSelect: () => void resumeSandbox(s).catch(() => {}) }
      : { kind: "item", label: "Pause", icon: Pause, disabled: c.pause, onSelect: () => void pauseSandbox(s).catch(() => {}) },
    { kind: "item", label: "Snapshot", icon: Camera, disabled: c.snapshot, onSelect: () => void snapshotSandbox(s) },
    {
      kind: "submenu",
      label: "Extend timeout",
      icon: Clock,
      disabled: c.extend || (extend.length ? false : "No choices in ui.sandboxes.extend_minutes"),
      items: extend.map((m): MenuEntry => ({ kind: "item", label: `${minutesLabel(m)} from now`, onSelect: () => void extendSandbox(s, m).catch(() => {}) })),
    },
    { kind: "separator" },
    { kind: "item", label: "Copy ID", icon: Copy, onSelect: () => copy(s.id, "Sandbox ID") },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void deleteSandbox(s).catch(() => {}) },
  ];
}
