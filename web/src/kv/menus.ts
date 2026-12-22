// The key-value store's context menu (canvas card and panel header): the
// primary, fastest actions first (open, add a key), then connect and copy,
// export and import, the tabs, and the dangerous ones last. The canvas adds
// its standard resource rows (rename, icon, colour, group, delete) around these.
import { Copy } from "lucide-react";
import { actionItem } from "@/actions/registry";
import { compatItem } from "@/compat/menus";
import type { MenuEntry } from "@/ui/menu-types";
// oxlint-disable-next-line import/no-unassigned-import -- registers the key-value actions
import "./actions";
import { connectServiceMenu } from "./connect";

const sep: MenuEntry = { kind: "separator" };

export function kvMenu(envId: string, id: string): MenuEntry[] {
  const t = { targets: [id] };
  return [
    actionItem("kv.open", t, "Open"),
    actionItem("kv.addKey", t, "Add a key…"),
    sep,
    connectServiceMenu(envId, id),
    compatItem(envId, id),
    {
      kind: "submenu",
      label: "Copy",
      icon: Copy,
      items: [actionItem("kv.copyUrl", t, "KV_URL"), actionItem("kv.copyToken", t, "KV_TOKEN"), actionItem("kv.copyReadToken", t, "KV_READ_TOKEN"), sep, actionItem("service.copyId", t, "Id")],
    },
    actionItem("kv.export", t, "Export"),
    actionItem("kv.import", t, "Import…"),
    sep,
    actionItem("kv.connect", t, "Connection"),
    actionItem("kv.settings", t, "Settings"),
    sep,
    actionItem("kv.rotate", t, "Rotate tokens…"),
    actionItem("kv.clear", t, "Clear namespace…"),
  ];
}
