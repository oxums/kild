// Context menus for every canvas surface (docs/18-ui-design.md table). Built
// lazily at open time from the registered actions, so menus, palette and
// shortcuts share one behaviour; only the quick pickers (Attach volume…, icon
// presets) are menu-only conveniences over the same operations. Wires are
// derived (D42), so there is no Connect or Disconnect anywhere.
import { ArrowUpRight, Boxes, Copy, HardDrive, Link2, LogOut, Plus, Scaling, Smile, Trash2 } from "lucide-react";
import { actionItem } from "@/actions/registry";
import { backupMenu } from "@/backups/menus";
import { cacheMenu } from "@/cache/menus";
import { bucketMenu } from "@/buckets/menus";
import { queueMenu } from "@/queues/menus";
import { connectQueueMenu } from "@/queues/connect";
import { kvMenu } from "@/kv/menus";
import { connectKVMenu } from "@/kv/connect";
import { vmMenu } from "@/vm/menus";
import type { Icon, WireRef } from "@/api/types";
import { bytes } from "@/lib/format";
import { signal } from "@/panel/panel-store";
import { emojiIcon } from "@/panel/Twemoji";
import type { MenuEntry } from "@/ui/menu-types";
import { colourMenu } from "./brand";
import { canvasHandle } from "./handle";
import { cardLinks, openUrl } from "./domains";
import { brandIcon, brands } from "./NodeIcon";
import * as ops from "./ops";
import { groupLabel } from "./VolumeSize";
import { mountFileMenu } from "@/panel/files/menus";
import { partMenu } from "@/data/ha/menus";
import { heldByGroup, isPart } from "@/data/ha/parts";
import { dataMenu } from "@/data/menus";
import { runtimeMenu } from "@/panel/runtime/menus";
import { releaseMenu } from "@/release/menu";
import { backendMenu } from "@/panel/backend-menu";
import { nodeConnectMenu } from "@/templates/actions";
import { functionEditorMenu } from "@/functions/editor-actions";
import { obsMenu } from "@/monitors/menus";
import { maintenanceMenu } from "@/router/menus";
import { accessMenu } from "@/access/actions";
import { showSuperuser } from "@/superuser/logic";
import { moveMenu } from "@/nodes/move-ops";

const sep: MenuEntry = { kind: "separator" };

export function paneMenu(): MenuEntry[] {
  return [
    actionItem("canvas.add", undefined, "Add service…"),
    actionItem("canvas.addDatabase"),
    actionItem("canvas.addFolder"),
    actionItem("canvas.addVolume"),
    actionItem("canvas.addBucket"),
    actionItem("canvas.addQueue"),
    actionItem("canvas.addKV"),
    actionItem("canvas.addVM"),
    actionItem("canvas.fromTemplate"),
    sep,
    actionItem("canvas.paste"),
    actionItem("canvas.selectAll"),
    sep,
    actionItem("canvas.autoLayout"),
    actionItem("canvas.fit"),
    actionItem("canvas.resetZoom"),
    actionItem("canvas.toggleMinimap"),
    actionItem("canvas.toggleSnap"),
    ...(ops.view(canvasHandle.get()?.envId ?? "")?.resources.some((r) => r.ha) ? [actionItem("canvas.toggleGroupParts")] : []),
    sep,
    actionItem("canvas.addNote"),
    actionItem("canvas.addGroup"),
    actionItem("canvas.export"),
    actionItem("env.saveTemplate"),
    sep,
    actionItem("nav.webhooks", undefined, "Project webhooks"),
    actionItem("nav.automations", undefined, "Project automations"),
    actionItem("nav.errors", undefined, "Project errors"),
    actionItem("nav.traces", undefined, "Project traces"),
    actionItem("nav.dashboards", undefined, "Project dashboards"),
    actionItem("nav.monitors", undefined, "Project monitors"),
  ];
}

const presets: { label: string; icon: Icon }[] = [
  { label: "Globe", icon: { kind: "emoji", value: "🌐" } },
  { label: "Rocket", icon: { kind: "emoji", value: "🚀" } },
  { label: "Gear", icon: { kind: "emoji", value: "⚙️" } },
  { label: "Lightning", icon: { kind: "emoji", value: "⚡" } },
  { label: "Package", icon: { kind: "emoji", value: "📦" } },
  { label: "Robot", icon: { kind: "emoji", value: "🤖" } },
  { label: "Mail", icon: { kind: "emoji", value: "✉️" } },
  { label: "Clock", icon: { kind: "emoji", value: "⏰" } },
];
const brandPresets = ["redis", "postgresql", "mysql", "mongodb", "nodejs", "nextjs", "python", "go", "nginx", "docker"];

function iconMenu(envId: string, id: string): MenuEntry {
  // A new icon keeps a colour the user picked.
  const color = ops.resourceOf(envId, id)?.icon.color;
  const pick = (icon: Icon) => void ops.setIcon(envId, id, color ? { ...icon, color } : icon);
  return {
    kind: "submenu",
    label: "Change icon",
    icon: Smile,
    items: [
      { kind: "label", label: "Emoji" },
      ...presets.map((p): MenuEntry => ({ kind: "item", label: p.label, icon: emojiIcon(p.icon.value), onSelect: () => pick(p.icon) })),
      sep,
      { kind: "label", label: "Logos" },
      ...brandPresets.map((b): MenuEntry => ({ kind: "item", label: brands[b]!.name, icon: brandIcon(b), onSelect: () => pick({ kind: "svgl", value: b }) })),
      sep,
      actionItem("service.changeIcon", { targets: [id] }, "More icons…"),
    ],
  };
}

/** Attach an unattached volume of the environment, or a new one; disabled with the reason at the limit. */
function attachMenu(envId: string, id: string): MenuEntry {
  const free = ops.freeVolumes(envId).sort((a, b) => a.name.localeCompare(b.name));
  return {
    kind: "submenu",
    label: "Attach volume",
    icon: HardDrive,
    disabled: ops.cannotAttach(envId, id),
    items: [
      ...(free.length ? [{ kind: "label", label: "Unattached" } as MenuEntry] : []),
      ...free.map((v): MenuEntry => ({
        kind: "item",
        label: v.sizeBytes ? `${v.name} · ${bytes(v.sizeBytes)}` : v.name,
        onSelect: () => void ops.attachVolume(envId, id, v.id),
      })),
      ...(free.length ? [sep] : []),
      { kind: "item", label: "New volume…", icon: Plus, onSelect: () => canvasHandle.get()?.openAdd("volume", { attachTo: id }) },
    ],
  };
}

/**
 * Open URL and Copy › URL (D75): one applied web domain is a plain row (the
 * service.openUrl / copyUrl actions, also with none: disabled with the
 * reason); several are a submenu, one row per domain, the first on O.
 */
function urlEntries(envId: string, id: string): { open: MenuEntry; copy: MenuEntry; any: boolean } {
  const t = { targets: [id] };
  const links = cardLinks(ops.resourceOf(envId, id));
  if (links.length < 2) return { open: actionItem("service.openUrl", t), copy: actionItem("service.copyUrl", t, "URL"), any: links.length > 0 };
  return {
    any: true,
    open: { kind: "submenu", label: "Open URL", icon: ArrowUpRight, items: links.map((l, i): MenuEntry => ({ kind: "item", label: l.host, shortcut: i ? undefined : ["o"], onSelect: () => openUrl(l.url) })) },
    copy: { kind: "submenu", label: "URL", icon: Link2, items: links.map((l): MenuEntry => ({ kind: "item", label: l.host, onSelect: () => ops.copyText(l.url, "URL") })) },
  };
}

export function nodeMenu(envId: string, id: string): MenuEntry[] {
  const part = ops.resourceOf(envId, id);
  if (part && isPart(part)) return partMenu(envId, part);
  if (ops.resourceOf(envId, id)?.kind === "bucket") return bucketMenu(envId, id);
  if (ops.resourceOf(envId, id)?.kind === "queue") {
    const q = { targets: [id] };
    return [...queueMenu(envId, id), sep, actionItem("service.rename", q), iconMenu(envId, id), colourMenu(envId, id), actionItem("service.group", q, "Group"), sep, actionItem("service.delete", q, "Delete…")];
  }
  if (ops.resourceOf(envId, id)?.kind === "kv") {
    const q = { targets: [id] };
    return [...kvMenu(envId, id), sep, actionItem("service.rename", q), iconMenu(envId, id), colourMenu(envId, id), actionItem("service.group", q, "Group"), sep, actionItem("service.delete", q, "Delete…")];
  }
  if (ops.resourceOf(envId, id)?.kind === "vm") {
    const q = { targets: [id] };
    const url = urlEntries(envId, id);
    return [...(url.any ? [url.open, sep] : []), ...vmMenu(envId, id), sep, actionItem("service.rename", q), iconMenu(envId, id), colourMenu(envId, id), actionItem("service.redeploy", q), actionItem("service.duplicate", q), actionItem("service.group", q, "Group"), sep, actionItem("service.delete", q, "Delete…")];
  }
  const t = { targets: [id] };
  const url = urlEntries(envId, id);
  return [
    // The primary action first when there is an address to open (D75); without one it stays, disabled, by Copy.
    ...(url.any ? [url.open, sep] : []),
    ...functionEditorMenu(envId, id),
    ...dataMenu(envId, id),
    ...(showSuperuser(ops.resourceOf(envId, id)) ? [actionItem("service.superuser", t)] : []),
    actionItem("service.rename", t),
    iconMenu(envId, id),
    colourMenu(envId, id),
    {
      kind: "submenu",
      label: "Copy",
      icon: Copy,
      items: [url.copy, actionItem("service.copyHost", t, "Internal hostname"), actionItem("service.copyId", t, "Id"), { kind: "separator" }, actionItem("service.copy", t, "Service (to paste)")],
    },
    ...(url.any ? [] : [url.open]),
    ...maintenanceMenu(envId, id),
    ...accessMenu(envId, id),
    sep,
    actionItem("service.redeploy", t),
    actionItem("service.restart", t),
    actionItem("service.upload", t),
    ...runtimeMenu(envId, id),
    ...releaseMenu(envId, id),
    ...backendMenu(envId, id),
    ...(part?.ha ? [] : moveMenu(envId, [id, ...(part?.volumes ?? []).map((v) => v.id)])), // a group chooses its machines itself
    sep,
    ...[nodeConnectMenu(envId, id), connectQueueMenu(envId, id), connectKVMenu(envId, id)].filter((m): m is MenuEntry => !!m),
    ...obsMenu(id),
    sep,
    actionItem("service.duplicate", t),
    actionItem("service.copyToEnv", t),
    actionItem("service.group", t, "Group"),
    attachMenu(envId, id),
    mountFileMenu(envId, id),
    ...backupMenu(envId, id),
    ...cacheMenu(envId, id),
    sep,
    actionItem("service.delete", t),
  ];
}

export function multiMenu(ids: string[]): MenuEntry[] {
  const t = { targets: ids };
  return [
    { kind: "label", label: `${ids.length} services` },
    // Bulk actions (src/bulk): one request, per-service results.
    actionItem("bulk.redeploy", t),
    actionItem("bulk.restart", t),
    actionItem("bulk.stop", t),
    sep,
    actionItem("service.group", t),
    actionItem("service.copy", t),
    actionItem("service.duplicate", t),
    actionItem("service.copyToEnv", t),
    actionItem("canvas.fitSelection", t),
    sep,
    actionItem("bulk.delete", t),
  ];
}

/** A wire: `source` holds the reference (or is the first end of a traffic-only wire). */
export function wireMenu(source: string, target: string, w: WireRef): MenuEntry[] {
  const ref = w.refs?.[0];
  const subject: Record<string, string> = { a: source, b: target, sources: w.sources.join(" ") };
  if (ref) Object.assign(subject, { refFrom: ref.from, refKey: w.refs!.every((r) => r.key === ref.key && r.from === ref.from) ? ref.key : "" });
  const t = { targets: [source], subject };
  return [actionItem("wire.showReferences", t), actionItem("wire.showTraffic", t)];
}

/** A volume tab under a service, or a standalone volume card (docs/18-ui-design.md table). */
export function volumeMenu(id: string): MenuEntry[] {
  const t = { targets: [id] };
  return [
    actionItem("volume.open", t),
    actionItem("volume.browse", t),
    actionItem("volume.snapshot", t),
    ...backupMenu(canvasHandle.get()?.envId ?? "", id),
    sep,
    actionItem("volume.resize", t),
    sizeGroupMenu(id),
    actionItem("volume.mountPath", t),
    actionItem("volume.fixPermissions", t),
    ...(ops.volumeOf(canvasHandle.get()?.envId ?? "", id)?.owner?.ha ? [] : moveMenu(canvasHandle.get()?.envId ?? "", [id])),
    {
      kind: "submenu",
      label: "Copy",
      icon: Copy,
      items: [actionItem("volume.copyName", t, "Name"), actionItem("volume.copyMount", t, "Mount path"), actionItem("volume.copyId", t, "Id")],
    },
    sep,
    actionItem("volume.detach", t),
    actionItem("volume.delete", t),
  ];
}

/** A volume's size group (D48): move it into one, make one, leave, edit the max, delete the group. */
function sizeGroupMenu(volumeId: string): MenuEntry {
  const envId = canvasHandle.get()?.envId ?? "";
  const groups = ops.sizeGroups(envId);
  const cur = ops.volumeOf(envId, volumeId)?.volume;
  const g = groups?.find((x) => x.id === cur?.sizeGroup);
  const open = (name: string) => {
    canvasHandle.get()?.openResource(volumeId);
    signal(name);
  };
  return {
    kind: "submenu",
    label: "Size group",
    icon: Boxes,
    disabled: groups ? heldByGroup(ops.volumeOf(envId, volumeId)?.owner, ops.view(envId)?.resources) : "This server doesn't support size groups yet. Update Kild.",
    items: [
      ...(groups?.length ? [{ kind: "label", label: "Share a group's max" } as MenuEntry] : []),
      ...(groups ?? []).map(
        (x): MenuEntry => ({ kind: "item", label: groupLabel(x), checked: x.id === g?.id, onSelect: () => x.id !== g?.id && void ops.joinSizeGroup(envId, volumeId, x.id) }),
      ),
      { kind: "item", label: "New group…", icon: Plus, onSelect: () => open("volume.group") },
      sep,
      {
        kind: "item",
        label: "Leave group",
        icon: LogOut,
        disabled: g ? false : "Not in a size group",
        onSelect: () => cur && void ops.leaveSizeGroup(envId, volumeId, ops.sizeToHold(cur.usedBytes)),
      },
      { kind: "item", label: g ? `Edit ${g.name}'s max…` : "Edit group max…", icon: Scaling, disabled: g ? false : "Not in a size group", onSelect: () => open("volume.groupMax") },
      { kind: "item", label: g ? `Delete ${g.name}…` : "Delete group…", icon: Trash2, danger: true, disabled: g ? false : "Not in a size group", onSelect: () => g && void ops.deleteSizeGroup(envId, g.id) },
    ],
  };
}
