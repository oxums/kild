// What the machine's card, panel, menus and the palette do. Power and
// snapshots act at once; adding, changing and deleting a machine are staged
// like every resource. A stop asks the system inside, as a tap on a computer's
// power button does; Force off is that button held down (UTM's and Proxmox'
// two ways to stop), so it is held here too and says what is lost.
import { ApiError } from "@/api/api";
import type { ID } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { canvasHandle } from "@/canvas/handle";
import { copyText, resourceOf, view } from "@/canvas/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { errorText } from "@/panel/ops";
import { vmApi, vmKey, type VmSnapshotView, type VmView } from "./api";
import { loginUser, snapshotTitle } from "./logic";
import { rereadVM, vmOf } from "./queries";
import { askSnapshot, during } from "./store";

const nameOf = (envId: ID, id: ID) => resourceOf(envId, id)?.name ?? "the machine";
/** The name the server has: a rename that is only staged is not it yet. */
const appliedName = (envId: ID, id: ID) => String(view(envId)?.changeset?.changes.find((c) => c.resourceId === id && c.path === "name")?.before ?? nameOf(envId, id));
const put = (id: ID, v: VmView) => queryClient.setQueryData(vmKey.view(id), v);
const fail = (title: string, e: unknown) => toast({ title, description: errorText(e), tone: "danger" });
const ignored = (e: unknown) => e instanceof ApiError && e.code === "vm_ignored_stop";

/** Opens the machine's panel on a tab (the canvas selects it). */
export const openVM = (id: ID, tab = "console") => canvasHandle.get()?.openResource(id, tab);

/**
 * Opens the machine's screen in a tab of its own (D396). A tab that shows it
 * already comes to the front: the screen goes to one window at a time.
 */
export function openDisplay(envId: ID, id: ID) {
  const project = view(envId)?.environment.projectId;
  if (!project) return;
  const path = displayPath(project, id);
  // Asked for by name only: with its address, a tab that is open already would load again and lose its connection.
  const tab = window.open("", `kild-display-${id}`);
  if (!tab) return;
  let there = "";
  try {
    there = tab.location.pathname;
  } catch {
    // somebody went to another site in it
  }
  if (there !== path) tab.location.href = path;
  tab.focus();
}
export const displayPath = (projectId: ID, id: ID) => `/p/${encodeURIComponent(projectId)}/vm/${encodeURIComponent(id)}/display`;

export async function start(envId: ID, id: ID) {
  try {
    put(id, await during(id, "start", () => vmApi.start(id)));
  } catch (e) {
    fail(`Couldn't start ${nameOf(envId, id)}`, e);
  }
}

export async function stop(envId: ID, id: ID) {
  const name = nameOf(envId, id);
  const ok = await confirm({
    title: `Shut ${name} down?`,
    body: "Kild asks the system to shut down and waits for it. Everything on the machine stops, and it stays off until you start it again. Its disk keeps everything.",
    confirmLabel: "Stop",
  });
  if (!ok) return;
  try {
    put(id, await during(id, "stop", () => vmApi.stop(id, false)));
    toast({ title: `${name} is off`, description: "It stays off until you start it.", action: { label: "Start", onClick: () => void start(envId, id) } });
  } catch (e) {
    if (ignored(e)) return askForce(envId, id, "stop");
    fail(`Couldn't stop ${name}`, e);
  }
}

/** On the screen's page a restart asks first: the button is beside the keys. */
export async function askRestart(envId: ID, id: ID) {
  if (await confirm({ title: `Restart ${nameOf(envId, id)}?`, body: "Kild asks the system to shut down, waits for it, and starts it again. What is open and not saved in it is lost. This page connects again by itself.", confirmLabel: "Restart" })) await restart(envId, id);
}

export async function restart(envId: ID, id: ID) {
  const name = nameOf(envId, id);
  try {
    put(id, await during(id, "restart", () => vmApi.restart(id, false)));
    toast({ title: `${name} restarted`, tone: "success" });
  } catch (e) {
    if (ignored(e)) return askForce(envId, id, "restart");
    fail(`Couldn't restart ${name}`, e);
  }
}

/** Cuts the power. After an ignored stop or restart it says so first, and that shutting down from inside loses nothing. */
async function askForce(envId: ID, id: ID, after?: "stop" | "restart") {
  const name = nameOf(envId, id);
  const again = after === "restart";
  const ok = await confirm({
    title: after ? `${name} did not shut down` : `Force ${name} off?`,
    body: after
      ? `The system was asked to, but did not in time, so it runs on. Nothing was lost. Shut it down from inside, with sudo poweroff on its console, or cut its power${again ? " and start it again" : ""}: then what it has not written to its disk is lost. Hold the button to do that.`
      : "This cuts its power, like holding down a computer's power button. What the system has not written to its disk is lost. Stop asks it to shut down first, and loses nothing. Hold the button to go on.",
    confirmLabel: again ? "Force restart" : "Force off",
    danger: true,
    hold: true,
  });
  if (!ok) return;
  try {
    put(id, await during(id, again ? "restart" : "force", () => (again ? vmApi.restart(id, true) : vmApi.stop(id, true))));
    toast(again ? { title: `${name} restarted`, tone: "success" } : { title: `${name} is off`, description: "Its power was cut. It stays off until you start it.", action: { label: "Start", onClick: () => void start(envId, id) } });
  } catch (e) {
    fail(again ? `Couldn't restart ${name}` : `Couldn't force ${name} off`, e);
  }
}
export const forceOff = (envId: ID, id: ID) => askForce(envId, id);

// ---------------------------------------------------------------- snapshots

/** Opens the Snapshots tab with the dialog that takes one. */
export function newSnapshot(id: ID) {
  openVM(id, "snapshots");
  askSnapshot(id);
}

export async function takeSnapshot(envId: ID, id: ID, name: string) {
  try {
    const s = await during(id, "snapshot", () => vmApi.snapshot(id, name.trim()));
    // The list shows it at once; the read that follows has the rest (the disk's use).
    queryClient.setQueryData<VmView>(vmKey.view(id), (v) => v && { ...v, snapshots: [s, ...v.snapshots.filter((x) => x.name !== s.name)] });
    toast({ title: `Snapshot of ${nameOf(envId, id)} taken`, description: s.clean ? "Clean: the guest agent held all writes for that moment." : "No guest agent answered, so its disk is as after a power cut.", tone: "success" });
  } catch (e) {
    fail(`Couldn't take a snapshot of ${nameOf(envId, id)}`, e);
  }
  rereadVM(envId, id);
}

const when = new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" });
export const snapshotWhen = (s: VmSnapshotView) => when.format(new Date(s.createdAt));
const called = (s: VmSnapshotView) => (snapshotTitle(s.name) ? `“${snapshotTitle(s.name)}”` : `the snapshot of ${snapshotWhen(s)}`);

export async function restoreSnapshot(envId: ID, id: ID, s: VmSnapshotView) {
  const name = appliedName(envId, id);
  const on = resourceOf(envId, id)?.status?.state === "active";
  const ok = await confirm({
    title: `Go back to ${called(s)}?`,
    body: `The disk of ${name} becomes as it was on ${snapshotWhen(s)}. Everything written to it since is lost${on ? ", and the machine restarts" : ""}. Take a snapshot now if you may want to come back to today.`,
    confirmLabel: "Restore",
    danger: true,
    typeToConfirm: name,
  });
  if (!ok) return;
  try {
    put(id, await during(id, "restore", () => vmApi.restore(id, s.name, name)));
    toast({ title: `${name} is back to ${called(s)}`, tone: "success" });
  } catch (e) {
    fail(`Couldn't restore ${called(s)}`, e);
  }
}

export async function deleteSnapshot(envId: ID, id: ID, s: VmSnapshotView) {
  const ok = await confirm({ title: `Delete ${called(s)}?`, body: `You can't go back to it any more. The disk of ${nameOf(envId, id)} is not touched.`, confirmLabel: "Delete", danger: true });
  if (!ok) return;
  const before = vmOf(id);
  if (before) put(id, { ...before, snapshots: before.snapshots.filter((x) => x.name !== s.name) });
  try {
    await vmApi.removeSnapshot(id, s.name);
    toast({ title: "Snapshot deleted" });
  } catch (e) {
    if (before) put(id, before);
    fail(`Couldn't delete ${called(s)}`, e);
  }
}

// ---------------------------------------------------------------- copying

export const copyAddress = (id: ID) => copyText(vmOf(id)?.address ?? "", "address");
/** The name other resources reach it by, as the card's and the guide's ssh line has it. */
const hostOf = (envId: ID, id: ID) => vmOf(id)?.hostname || (resourceOf(envId, id)?.internalHost ?? "").replace(/\.internal$/, "");
export const sshCommand = (envId: ID, id: ID) => `ssh ${loginUser(resourceOf(envId, id)?.source?.image) ?? "root"}@${hostOf(envId, id)}`;
export const consoleCommand = (envId: ID, id: ID) => `kild vm console ${hostOf(envId, id)}`;
