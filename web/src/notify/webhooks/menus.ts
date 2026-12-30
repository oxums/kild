// Context menus: the fastest path to every action on an endpoint row and a
// delivery row. Each entry also exists as a button on the screen (and the
// endpoint ones in the command palette).
import type { QueryClient } from "@tanstack/react-query";
import { Braces, Copy, Eye, Filter, Fingerprint, History, KeyRound, Link2, Pause, Pencil, Play, RotateCw, Send, SquareTerminal, Trash2 } from "lucide-react";
import { copy } from "@/panel/ops";
import type { MenuEntry } from "@/ui/menu-types";
import { hooks } from "./api";
import { curlOf, parseDurations, prettyJson, spanLabel, usesSecret } from "./logic";
import { deleteWebhook, errText, redeliver, resendFailed, resumeWebhook, revealSecret, rotateSecret, sendTest } from "./queries";
import { hookSetting } from "./settings";
import { openEditor, setHookUi } from "./store";
import type { Webhook, WebhookDeliverySummary } from "./types";
import { toast } from "@/ui/toast";

/** "Resend failed since…" choices from ui.webhooks.resend_presets. In render pass `presets` from useHookSetting. */
export function resendItems(w: Webhook, presets = hookSetting("ui.webhooks.resend_presets")): MenuEntry[] {
  const spans = parseDurations(presets);
  return (spans.length ? spans : [86_400_000]).map((ms) => {
    const label = spanLabel(ms);
    return { kind: "item", label: `Last ${label}`, onSelect: () => void resendFailed(w, ms, label) };
  });
}

export function endpointMenu(qc: QueryClient, w: Webhook, opts: { select?: () => void; presets?: string } = {}): MenuEntry[] {
  return [
    ...(opts.select ? [{ kind: "item", label: "Show deliveries", icon: History, onSelect: opts.select } as MenuEntry] : []),
    { kind: "item", label: "Send test", icon: Send, shortcut: ["t"], onSelect: () => void sendTest(qc, w) },
    { kind: "item", label: "Edit…", icon: Pencil, shortcut: ["e"], onSelect: () => openEditor(w) },
    { kind: "item", label: "Copy URL", icon: Link2, onSelect: () => void copy(w.url, "URL") },
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void copy(w.id, "webhook id") },
    { kind: "separator" },
    w.paused
      ? { kind: "item", label: "Resume", icon: Play, shortcut: ["p"], onSelect: () => void resumeWebhook(qc, w) }
      : { kind: "item", label: "Pause…", icon: Pause, shortcut: ["p"], onSelect: () => setHookUi({ pausing: w }) },
    { kind: "submenu", label: "Resend failed since", icon: RotateCw, items: resendItems(w, opts.presets) },
    { kind: "separator" },
    ...(usesSecret(w)
      ? ([
          { kind: "item", label: "Show signing secret…", icon: Eye, onSelect: () => void revealSecret(w) },
          { kind: "item", label: "Rotate secret…", icon: KeyRound, onSelect: () => void rotateSecret(qc, w) },
          { kind: "separator" },
        ] satisfies MenuEntry[])
      : []),
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, shortcut: ["delete"], onSelect: () => void deleteWebhook(qc, w) },
  ];
}

async function withBody(id: string, pick: (d: Awaited<ReturnType<typeof hooks.delivery>>) => string, what: string) {
  try {
    await copy(pick(await hooks.delivery(id)), what);
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't copy the ${what}`, description: errText(err) });
  }
}

export function deliveryMenu(qc: QueryClient, d: WebhookDeliverySummary, opts: { filterType: (t: string) => void; toggle: () => void; expanded: boolean }): MenuEntry[] {
  return [
    { kind: "item", label: opts.expanded ? "Collapse" : "Show attempts", icon: History, shortcut: ["enter"], onSelect: opts.toggle },
    { kind: "item", label: "Redeliver now", icon: RotateCw, shortcut: ["r"], onSelect: () => void redeliver(qc, d.id) },
    { kind: "separator" },
    { kind: "item", label: "Copy webhook-id", icon: Fingerprint, onSelect: () => void copy(d.id, "webhook-id") },
    { kind: "item", label: "Copy payload", icon: Braces, onSelect: () => void withBody(d.id, (x) => prettyJson(x.body), "payload") },
    {
      kind: "item",
      label: "Copy as curl",
      icon: SquareTerminal,
      disabled: d.attempts ? false : "Not sent yet: nothing to replay",
      onSelect: () => void withBody(d.id, (x) => curlOf(x, x.attempts.at(-1)!), "curl command"),
    },
    { kind: "separator" },
    { kind: "item", label: `Only ${d.eventType}`, icon: Filter, onSelect: () => opts.filterType(d.eventType) },
    ...(d.eventType.includes(".") ? [{ kind: "item", label: `Only ${d.eventType.split(".")[0]}.*`, icon: Filter, onSelect: () => opts.filterType(`${d.eventType.split(".")[0]}.*`) } as MenuEntry] : []),
  ];
}
