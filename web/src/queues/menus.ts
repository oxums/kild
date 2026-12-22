// The queue's context menu (canvas card and panel header): the primary,
// fastest actions first (send, peek, retry dead letters), then connect and
// copy, the tabs, and the dangerous ones last. The canvas adds its standard
// resource rows (rename, icon, colour, group, delete) around these.
import { Copy } from "lucide-react";
import { actionItem } from "@/actions/registry";
import { compatItem } from "@/compat/menus";
import type { MenuEntry } from "@/ui/menu-types";
// oxlint-disable-next-line import/no-unassigned-import -- registers the queue actions
import "./actions";
import { connectServiceMenu } from "./connect";

const sep: MenuEntry = { kind: "separator" };

export function queueMenu(envId: string, id: string): MenuEntry[] {
  const t = { targets: [id] };
  return [
    actionItem("queue.send", t, "Send a test message…"),
    actionItem("queue.peek", t),
    actionItem("queue.requeueAll", t),
    sep,
    connectServiceMenu(envId, id),
    compatItem(envId, id),
    {
      kind: "submenu",
      label: "Copy",
      icon: Copy,
      items: [
        actionItem("queue.copyUrl", t, "QUEUE_URL"),
        actionItem("queue.copyToken", t, "QUEUE_TOKEN"),
        actionItem("queue.copyPublishToken", t, "QUEUE_PUBLISH_TOKEN"),
        sep,
        actionItem("service.copyId", t, "Id"),
      ],
    },
    sep,
    actionItem("queue.metrics", t, "Metrics"),
    actionItem("queue.consumers", t, "Consumers"),
    actionItem("queue.settings", t, "Settings"),
    sep,
    actionItem("queue.rotate", t, "Rotate tokens…"),
    actionItem("queue.purge", t, "Purge…"),
  ];
}
