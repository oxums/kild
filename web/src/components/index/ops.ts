// What an admin does to a component of the index, shared by the cards, their
// menus, the detail sheet and the withdrawn banner. Installing itself is in
// ./InstallDialog: it always shows what a version asks for first.
import { ClipboardCopy, Code, Copy, Download, FileCog, PanelRightOpen, Pin, PinOff, SquareArrowOutUpRight, Trash2 } from "lucide-react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { copy, errorText } from "@/panel/ops";
import { setComponentEnabled } from "@/screens/component-state";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { packagesKey } from "../api";
import { indexApi, type IndexItem } from "./api";
import { asksMore, buttonState, installCommand, isMine, joined, plural, running, safeUrl, updatePlan } from "./logic";
import { ik, patchItem, putOperation } from "./queries";

/** What only the page can do: its sheet, its dialogs and its filters. */
export interface PageActions {
  open(i: IndexItem): void;
  /** The permission sheet. version: another one than the newest. */
  install(i: IndexItem, version?: string): void;
  /** The component's add form. */
  setUp(i: IndexItem): void;
  showUpdates(): void;
}

const again = () => queryClient.invalidateQueries({ queryKey: ik.all });
const instancesOf = async (id: string) => (await queryClient.fetchQuery({ queryKey: qk.components, queryFn: () => api.components() })).filter((c) => c.component === id);

/** Reads every index now; how each went is in its line. */
export async function checkNow() {
  try {
    queryClient.setQueryData(ik.list, await indexApi.refresh());
    void again();
  } catch (e) {
    toast({ title: "Couldn't check the indexes", description: errorText(e), tone: "danger" });
  }
}

export async function cancelInstall(i: IndexItem) {
  try {
    await indexApi.cancel(i.id);
  } catch (e) {
    toast({ title: `Couldn't cancel ${i.name}`, description: errorText(e), tone: "danger" });
    void again();
  }
}

export async function pinItem(i: IndexItem, pinned: boolean): Promise<void> {
  const set = (on: boolean) => patchItem(i.id, i.index, (x) => ({ installed: x.installed && { ...x.installed, pinned: on } }));
  set(pinned);
  try {
    await indexApi.pin(i.id, pinned);
    toast({
      title: pinned ? `${i.name} stays on ${i.installed!.version}` : `${i.name} is no longer pinned`,
      description: pinned ? "No automatic updates, and Update all skips it. You can still update it yourself." : undefined,
      tone: "success",
      undo: () => pinItem(i, !pinned),
    });
  } catch (e) {
    set(!pinned);
    toast({ title: pinned ? `Couldn't pin ${i.name}` : `Couldn't unpin ${i.name}`, description: errorText(e), tone: "danger" });
  }
}

/** Why it cannot be uninstalled now. */
export const cannotUninstall = (i: IndexItem): string | false => {
  const n = i.installed?.instances ?? 0;
  if (running(i.operation)) return "It is being installed right now";
  return n > 0 && `${plural(n, "instance")} ${n === 1 ? "runs" : "run"} it: delete ${n === 1 ? "it" : "them"} on the Components page first`;
};

export async function uninstallItem(i: IndexItem): Promise<void> {
  const ok = await confirm({
    title: `Uninstall ${i.name}?`,
    body: `Deletes ${i.installed!.file} from this server. Nothing runs on it now.${i.gone ? " No index lists it any more, so it cannot be installed from here again." : " You can install it again from here."}`,
    confirmLabel: "Uninstall",
    danger: true,
  });
  if (!ok) return;
  try {
    await indexApi.uninstall(i.installed!.file);
    toast({ title: `${i.name} is uninstalled`, tone: "success" });
  } catch (e) {
    toast({ title: `Couldn't uninstall ${i.name}`, description: errorText(e), tone: "danger" });
  }
  void again();
  void queryClient.invalidateQueries({ queryKey: packagesKey });
  void queryClient.invalidateQueries({ queryKey: qk.components });
}

/** Its instance when there is one, else the list they are in. */
export async function openInstance(i: IndexItem) {
  const first = await instancesOf(i.id).then((l) => l[0], () => undefined);
  void (first ? router.navigate({ to: "/components/$id", params: { id: first.id } }) : router.navigate({ to: "/components" }));
}

/** Disables its instances one by one: each asks, and says when something still needs it. */
export async function stopItem(i: IndexItem) {
  try {
    for (const c of await instancesOf(i.id)) if (c.enabled) await setComponentEnabled(queryClient, c, false);
  } catch (e) {
    toast({ title: `Couldn't stop ${i.name}`, description: errorText(e), tone: "danger" });
  }
}

/** Updates everything that asks for nothing new. The rest is only counted: a person has to read it. */
export async function updateAll(items: readonly IndexItem[], showUpdates: () => void) {
  const { now, review } = updatePlan(items);
  const steps = now.map((i) => `${i.name} ${i.installed!.version} to ${i.latest!.version}`);
  const ok = await confirm({
    title: `Update ${plural(now.length, "component")}?`,
    body: `${joined(steps)}. ${now.length === 1 ? "It asks" : "They ask"} for nothing new. Each restarts for a moment; one that does not come back returns to the version before.`,
    confirmLabel: now.length === 1 ? "Update" : `Update ${now.length}`,
  });
  if (!ok) return;
  const failed: string[] = [];
  for (const i of now)
    try {
      putOperation(await indexApi.install(i.id, { index: i.index, version: i.latest!.version, consent: i.latest!.consent }));
    } catch (e) {
      failed.push(`${i.name}: ${errorText(e)}`);
    }
  const started = now.length - failed.length;
  const rest = review.length ? `${review.length} ${review.length === 1 ? "needs" : "need"} your review.` : "";
  toast({
    title: started ? `Updating ${plural(started, "component")}` : "Nothing was updated",
    description: [...failed, rest].filter(Boolean).join(" ") || undefined,
    tone: failed.length ? "danger" : "info",
    action: rest ? { label: "Review", onClick: showUpdates } : undefined,
  });
}

const open = (url: string | undefined) => void (url && window.open(url, "_blank", "noopener,noreferrer"));

/** The menu of a card, and the same behind "more" in the detail sheet. */
export function itemMenu(i: IndexItem, page: PageActions, inSheet = false): MenuEntry[] {
  const s = buttonState(i);
  const mine = isMine(i);
  const source = safeUrl(i.source);
  const busy = running(i.operation);
  const first: MenuEntry = i.update
    ? { kind: "item", label: asksMore(i) ? "Update, asks for more…" : "Update…", icon: Download, disabled: busy && "It is being installed right now", onSelect: () => page.install(i) }
    : mine && s.kind !== "reinstall"
      ? i.installed!.instances > 0
        ? { kind: "item", label: "Open instance", icon: SquareArrowOutUpRight, onSelect: () => void openInstance(i) }
        : { kind: "item", label: "Set up…", icon: FileCog, disabled: busy ? "It is being installed right now" : s.kind === "blocked" && s.tip, onSelect: () => page.setUp(i) }
      : { kind: "item", label: s.kind === "reinstall" ? "Reinstall…" : "Install…", icon: Download, disabled: busy ? "It is being installed right now" : s.kind === "blocked" && s.tip, onSelect: () => page.install(i) };
  return [
    first,
    ...(inSheet ? [] : [{ kind: "item", label: "Open", icon: PanelRightOpen, onSelect: () => page.open(i) } as MenuEntry]),
    { kind: "separator" },
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void copy(i.id, "the id") },
    { kind: "item", label: "Copy install command", icon: ClipboardCopy, onSelect: () => void copy(installCommand(i.id), "the command") },
    { kind: "item", label: "View source", icon: Code, disabled: !source && "Its publisher lists no source", onSelect: () => open(source) },
    { kind: "separator" },
    i.installed?.pinned && mine
      ? { kind: "item", label: "Unpin", icon: PinOff, onSelect: () => void pinItem(i, false) }
      : { kind: "item", label: "Pin this version", icon: Pin, disabled: !mine && "It is not installed from this index", onSelect: () => void pinItem(i, true) },
    { kind: "item", label: "Uninstall…", icon: Trash2, danger: true, disabled: mine ? cannotUninstall(i) : "It is not installed from this index", onSelect: () => void uninstallItem(i) },
  ];
}
