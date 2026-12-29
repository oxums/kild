// The bucket's context menu (canvas node and panel header): the primary,
// fastest actions first, then copy, keys, settings, and the dangerous ones last.
import { Code, Copy } from "lucide-react";
import { actionItem } from "@/actions/registry";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import { backupMenu } from "@/backups/menus";
import type { MenuEntry } from "@/ui/menu-types";
// oxlint-disable-next-line import/no-unassigned-import -- registers the bucket actions
import "./actions";
import { configOf, copySnippet } from "./ops";
import { bucketOf } from "./queries";
import { snippetTabs } from "./snippets";

const sep: MenuEntry = { kind: "separator" };

export function bucketMenu(envId: string, id: string): MenuEntry[] {
  const t = { targets: [id] };
  const b = bucketOf(envId, id);
  const live = !!b && !b.deletedAt;
  if (b?.deletedAt) return [actionItem("bucket.restore", t), actionItem("bucket.open", t), sep, actionItem("bucket.copyName", t, "Copy S3 name"), sep, actionItem("bucket.erase", t)];
  return [
    actionItem("bucket.open", t),
    actionItem("bucket.browse", t),
    actionItem("bucket.upload", t),
    sep,
    mentionItem(resourceMention(envId, id)),
    {
      kind: "submenu",
      label: "Copy",
      icon: Copy,
      items: [
        actionItem("bucket.copyName", t, "S3 name"),
        actionItem("bucket.copyEndpoint", t, "Endpoint"),
        actionItem("bucket.copyPublicUrl", t, "Public URL"),
        actionItem("bucket.copyKeyId", t, "ACCESS_KEY_ID"),
        sep,
        {
          kind: "submenu",
          label: "Snippet",
          icon: Code,
          disabled: live ? false : "Deploy the bucket first",
          items: snippetTabs.filter((s) => s.id !== "curl").map((s): MenuEntry => ({ kind: "item", label: s.label, onSelect: () => void copySnippet(envId, id, s.id) })),
        },
      ],
    },
    sep,
    actionItem("bucket.newKey", t),
    actionItem("bucket.rotate", t),
    actionItem("bucket.connect", t, "Connect"),
    actionItem("bucket.settings", t, "Settings"),
    actionItem("bucket.access", t, "Access and CORS"),
    configOf(envId, id).publicRead ? actionItem("bucket.makePrivate", t, "Make private") : actionItem("bucket.makePublic", t, "Make public…"),
    ...backupMenu(envId, id),
    sep,
    actionItem("bucket.empty", t),
    actionItem("bucket.delete", t, "Delete…"),
  ];
}
