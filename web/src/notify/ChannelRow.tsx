// One channel: type, name, where it delivers and what, health, the enabled
// switch and a Send test whose result springs open under the row.
import { useQueryClient } from "@tanstack/react-query";
import { CircleCheck, CircleX, Copy, Ellipsis, Gamepad2, Hash, Inbox, Mail, MessagesSquare, Pencil, Power, Send, Trash2, Webhook, X, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { ApiError } from "@/api/api";
import { NodeIcon } from "@/canvas/NodeIcon";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/screens/doctor-parts";
import { problemOf } from "@/screens/fields";
import { Button, IconButton, useBusy } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { notify } from "./api";
import { eventSummary, healthOf, targetSummary, TYPE_LABEL, type Health } from "./logic";
import { dropChannel, nk, putChannel } from "./queries";
import type { Channel, ChannelType, EventType, TestResult } from "./types";

export const TYPE_ICON: Record<ChannelType, LucideIcon> = { email: Mail, slack: Hash, discord: Gamepad2, webhook: Webhook, inapp: Inbox, chat: MessagesSquare };
// Brand logos from SVGL where the channel is a product people recognise by its mark.
const BRAND: Partial<Record<ChannelType, string>> = { slack: "slack", discord: "discord" };

/** A channel type's icon: the SVGL logo for Slack and Discord, a Lucide glyph otherwise. */
export function ChannelIcon({ type, size }: { type: ChannelType; size: number }) {
  const slug = BRAND[type];
  if (slug) return <NodeIcon icon={{ kind: "svgl", value: slug }} name={TYPE_LABEL[type]} size={size} />;
  const I = TYPE_ICON[type];
  return <I size={size} strokeWidth={1.8} aria-hidden />;
}

const healthDot: Record<Health, string> = {
  ok: "bg-live shadow-[0_0_0_3px_color-mix(in_oklab,var(--color-live)_18%,transparent)]",
  failing: "bg-danger shadow-[0_0_0_3px_color-mix(in_oklab,var(--color-danger)_20%,transparent)]",
  idle: "bg-transparent shadow-[inset_0_0_0_1.5px_var(--color-old)]",
  off: "bg-fg-faint",
};

function healthText(c: Channel, h: Health): string {
  if (h === "off") return "Turned off: nothing is delivered.";
  if (h === "failing") return `${c.failures ? `${c.failures} failed deliver${c.failures === 1 ? "y" : "ies"} in a row. ` : ""}${c.lastError ?? "The last delivery failed."}`;
  if (h === "idle") return "Nothing delivered yet. Send a test to check it.";
  return `Last delivered ${ago(c.lastSuccessAt!)}.`;
}

/** Explains a refused change in words, with who may do it for 403. */
export function channelError(title: string, err: unknown, project: boolean) {
  const p = problemOf(err);
  const who = err instanceof ApiError && err.status === 403 && project ? " Project channels can be changed by the project's owners and admins; ask one of them, or ask for the admin role." : "";
  toast({ tone: "danger", title, description: `${p.title}${p.detail ? `. ${p.detail}` : ""}${who}` });
}

export function ChannelRow({ channel: c, projectId, events, onEdit, onDuplicate }: { channel: Channel; projectId?: string; events: EventType[]; onEdit: () => void; onDuplicate: () => void }) {
  const qc = useQueryClient();
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const [result, setResult] = useState<TestResult | null>(null);
  const { busy, spinning, track } = useBusy();
  const health = healthOf(c);

  const test = () => {
    if (busy) return;
    setResult(null);
    void track(
      notify.testChannel(c.id, projectId).then(
        (r) => {
          setResult(r);
          // The server records the attempt on the channel (lastSuccessAt / lastError): pick it up.
          void qc.invalidateQueries({ queryKey: nk.channels(projectId) });
        },
        (err) => channelError(`Couldn't test “${c.name}”`, err, !!projectId),
      ),
    );
  };

  const setEnabled = async (enabled: boolean) => {
    putChannel(qc, { ...c, enabled }, projectId);
    try {
      putChannel(qc, await notify.updateChannel(c.id, { enabled }, projectId), projectId);
    } catch (err) {
      putChannel(qc, c, projectId);
      channelError(`Couldn't turn “${c.name}” ${enabled ? "on" : "off"}`, err, !!projectId);
    }
  };

  const remove = async () => {
    const ok = await confirm(
      projectId
        ? { title: `Delete “${c.name}”?`, body: "Everyone in the project stops getting notifications through this channel. This can't be undone.", confirmLabel: "Delete channel", danger: true, typeToConfirm: c.name }
        : { title: `Delete “${c.name}”?`, body: "You stop getting notifications through it. This can't be undone.", confirmLabel: "Delete channel", danger: true },
    );
    if (!ok) return;
    try {
      await notify.deleteChannel(c.id, projectId, projectId ? c.name : undefined);
      dropChannel(qc, c.id, projectId);
      toast({ tone: "success", title: `Deleted “${c.name}”` });
    } catch (err) {
      channelError(`Couldn't delete “${c.name}”`, err, !!projectId);
    }
  };

  const entries = (): MenuEntry[] => [
    { kind: "item", label: "Send test", icon: Send, onSelect: test, disabled: c.enabled ? false : "Turn the channel on to test it" },
    { kind: "item", label: "Edit…", icon: Pencil, onSelect: onEdit },
    { kind: "item", label: c.enabled ? "Disable" : "Enable", icon: Power, onSelect: () => void setEnabled(!c.enabled) },
    { kind: "item", label: "Duplicate…", icon: Copy, onSelect: onDuplicate, disabled: c.type === "chat" ? "Add another chat channel under the project's chat section" : false },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void remove() },
  ];
  const menu = useContextMenu(entries);

  return (
    <div onContextMenu={menu} className="border-b border-line last:border-b-0">
      <div className="flex h-14 items-center gap-3 px-3">
        <span className={cn("grid size-8 shrink-0 place-items-center rounded-sm bg-surface-3 text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] transition-opacity", !c.enabled && "opacity-50")}>
          <ChannelIcon type={c.type} size={15} />
        </span>
        <div className={cn("min-w-0 flex-1 transition-opacity", !c.enabled && "opacity-60")}>
          <div className="truncate text-[13px] font-medium text-fg">{c.name}</div>
          <div className="truncate text-xs text-fg-subtle">
            <span className={c.type === "email" || c.type === "inapp" ? "" : "font-mono text-2xs"}>{targetSummary(c)}</span>
            <span className="px-1.5 text-fg-faint">·</span>
            {eventSummary(c.events, c.minSeverity, events)}
          </div>
        </div>
        <Tip content={<span className="max-w-64 text-pretty">{healthText(c, health)}</span>}>
          {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a status dot */}
          <span role="img" aria-label={healthText(c, health)} className="grid size-6 place-items-center">
            <span className={cn("size-2 rounded-full transition-[background-color,box-shadow] duration-300", healthDot[health])} />
          </span>
        </Tip>
        <Button size="xs" variant="ghost" icon={Send} pending={spinning} disabled={!c.enabled} title={c.enabled ? undefined : "Turn the channel on to test it"} onClick={test}>
          Send test
        </Button>
        <Switch checked={c.enabled} onCheckedChange={(v) => void setEnabled(v)} aria-label={`${c.name} enabled`} />
        <DropdownMenu align="end" entries={entries()} trigger={<IconButton label="More" icon={Ellipsis} size="icon-sm" />} />
      </div>
      {health === "failing" && c.lastError && !result && (
        <div className="-mt-1.5 flex gap-1.5 px-3 pb-2.5 pl-14 text-xs text-pretty text-danger/90">
          <CircleX size={13} className="mt-0.5 shrink-0" />
          <span>{c.lastError}</span>
        </div>
      )}
      <AnimatePresence initial={false}>
        {result && (
          <motion.div
            initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            <div
              // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a live region around rich content
              role="status"
              className={cn(
                "mx-3 mb-2.5 ml-14 flex gap-2 rounded-md px-3 py-2 text-xs",
                result.ok ? "bg-live/[0.08] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-live)_25%,transparent)]" : "bg-danger/[0.09] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_30%,transparent)]",
              )}
            >
              {result.ok ? <CircleCheck size={14} className="mt-px shrink-0 text-live" /> : <CircleX size={14} className="mt-px shrink-0 text-danger" />}
              <div className="min-w-0 flex-1">
                <div className="text-fg">
                  {result.message}
                  <span className="ml-1.5 font-mono text-2xs text-fg-subtle">
                    {result.status ? `${result.status} · ` : ""}
                    {result.durationMs}ms
                  </span>
                </div>
                {result.fix && (
                  <div className="mt-1 flex items-start gap-1 text-fg-muted">
                    <span className="min-w-0 flex-1 text-pretty">{result.fix}</span>
                    <CopyButton text={result.fix} label="Copy fix" />
                  </div>
                )}
              </div>
              <button type="button" aria-label="Dismiss" onClick={() => setResult(null)} className="grid size-5 shrink-0 place-items-center rounded-xs text-fg-subtle outline-none k-ring hover:text-fg">
                <X size={12} />
              </button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
