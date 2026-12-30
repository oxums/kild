// The endpoint column: one row per webhook with its health (dots, success
// rate, paused/failing state) and the header card of the selected one with
// every action and the inline Send test result.
import { useQueryClient } from "@tanstack/react-query";
import { CircleAlert, CircleCheck, CircleDashed, CirclePause, Ellipsis, KeyRound, Layers, Pause, Pencil, Play, RotateCw, Send, TriangleAlert, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { KeyboardEvent } from "react";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { Tip } from "@/ui/tooltip";
import { moveFocus } from "../parts";
import { healthOf, ms, PAUSED_BY_LABEL, rateLabel, usesSecret, type HealthState } from "./logic";
import { endpointMenu, resendItems } from "./menus";
import { CopyButton, FormatBadge, HealthDots, Pill, useNow } from "./parts";
import { deleteWebhook, host, resumeWebhook, revealSecret, rotateSecret, sendTest } from "./queries";
import { useHookSetting } from "./settings";
import { openEditor, setHookUi, useHookUi, type InlineResult } from "./store";
import type { Webhook } from "./types";

const healthGlyph: Record<HealthState, { icon: typeof CircleCheck; cls: string; label: string }> = {
  healthy: { icon: CircleCheck, cls: "bg-live/12 text-live", label: "Healthy" },
  degraded: { icon: TriangleAlert, cls: "bg-warning/14 text-warning", label: "Some deliveries fail" },
  failing: { icon: CircleAlert, cls: "bg-danger/14 text-danger", label: "Failing" },
  paused: { icon: CirclePause, cls: "bg-tint/[0.06] text-fg-muted", label: "Paused" },
  idle: { icon: CircleDashed, cls: "bg-tint/[0.06] text-fg-subtle", label: "No deliveries yet" },
};

export function HealthGlyph({ state, className }: { state: HealthState; className?: string }) {
  const g = healthGlyph[state];
  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- an icon tile, not an image file
    <span role="img" aria-label={g.label} title={g.label} className={cn("grid size-6 shrink-0 place-items-center rounded-xs transition-colors duration-[calc(200ms*var(--k-dur,1))]", g.cls, className)}>
      <g.icon size={13} strokeWidth={2.1} aria-hidden />
    </span>
  );
}

// ---------------------------------------------------------------- inline result

/** The outcome of Send test or Redeliver, sprung open under its trigger. */
export function InlineResultView({ r, onDismiss, compact }: { r: InlineResult | undefined; onDismiss: () => void; compact?: boolean }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const a = r?.delivery?.attempts.at(-1);
  const ok = !!a?.ok;
  return (
    <AnimatePresence initial={false}>
      {r && (
        <motion.div
          key={r.at}
          initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
          animate={{ height: "auto", opacity: 1 }}
          exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
          transition={spring}
          className="overflow-hidden"
        >
          {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a live region around rich content */}
          <div className={cn("mt-1.5 flex items-start gap-2 rounded-sm px-2.5 py-1.5 text-xs", ok ? "bg-live/10" : "bg-danger/10")} role="status">
            {ok ? <CircleCheck size={13} className="mt-px shrink-0 text-live" /> : <CircleAlert size={13} className="mt-px shrink-0 text-danger" />}
            <div className="min-w-0 flex-1">
              <div className="flex items-center gap-2 font-mono text-2xs">
                <span className={ok ? "text-live" : "text-danger"}>{a ? (a.statusCode ? `${a.statusCode}` : (a.errorCode ?? "no answer")) : "request failed"}</span>
                {a && <span className="text-fg-subtle">{ms(a.durationMs)}</span>}
                {a?.manual && <span className="text-fg-subtle">attempt {a.n}</span>}
              </div>
              {(r.error || (!ok && a?.error)) && <p className={cn("text-pretty text-fg-muted", compact && "line-clamp-2")}>{r.error ?? a?.error}</p>}
              {ok && !compact && <p className="text-fg-muted">Delivered. The receiver answered in {ms(a!.durationMs)}.</p>}
            </div>
            <button type="button" aria-label="Dismiss" onClick={onDismiss} className="grid size-5 shrink-0 place-items-center rounded-xs text-fg-subtle outline-none k-ring hover:text-fg">
              <X size={12} />
            </button>
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

const dropTest = (id: string) => setHookUi((s) => ({ tests: Object.fromEntries(Object.entries(s.tests).filter(([k]) => k !== id)) }));

// ---------------------------------------------------------------- list

export function EndpointList({
  hooks,
  selected,
  onSelect,
  onOpenDelivery,
}: {
  hooks: Webhook[];
  selected: string | undefined;
  onSelect: (id: string | undefined) => void;
  onOpenDelivery: (webhookId: string, deliveryId: string) => void;
}) {
  const qc = useQueryClient();
  const slots = useHookSetting("ui.webhooks.health_dots");
  const tests = useHookUi((s) => s.tests);
  const now = useNow(30_000);

  const keys = (e: KeyboardEvent<HTMLElement>, w?: Webhook) => {
    if (moveFocus(e.currentTarget.parentElement, e.key)) return e.preventDefault();
    if (!w) return;
    const k = e.key.toLowerCase();
    if (k === "t") void sendTest(qc, w);
    else if (k === "e") openEditor(w);
    else if (k === "p") {
      if (w.paused) void resumeWebhook(qc, w);
      else setHookUi({ pausing: w });
    }
    else if (e.key === "Delete" || e.key === "Backspace") void deleteWebhook(qc, w);
    else return;
    e.preventDefault();
  };

  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- rich rows, not a native select
    <div role="listbox" aria-label="Webhooks" className="flex flex-col gap-0.5">
      <div
        // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a rich row in an ARIA listbox
        role="option"
        tabIndex={0}
        aria-selected={!selected}
        onClick={() => onSelect(undefined)}
        onKeyDown={(e) => {
          if (e.key === "Enter") onSelect(undefined);
          keys(e);
        }}
        className={rowCls(!selected)}
      >
        <span className="grid size-6 shrink-0 place-items-center rounded-xs bg-tint/[0.06] text-fg-muted">
          <Layers size={13} strokeWidth={2} />
        </span>
        <div className="min-w-0 flex-1">
          <div className="text-[13px] font-medium text-fg">All webhooks</div>
          <div className="text-2xs text-fg-subtle">Every delivery of the project</div>
        </div>
      </div>
      {hooks.map((w) => {
        const h = healthOf(w, slots);
        const active = w.id === selected;
        return (
          <div key={w.id} className="flex flex-col">
            <div
              // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a rich row in an ARIA listbox
              role="option"
              tabIndex={0}
              aria-selected={active}
              data-id={w.id}
              onClick={() => onSelect(w.id)}
              onKeyDown={(e) => {
                if (e.key === "Enter") onSelect(w.id);
                keys(e, w);
              }}
              onContextMenu={(e) => openContextMenu(e, endpointMenu(qc, w, { select: () => onSelect(w.id) }))}
              className={cn(rowCls(active), "group/row")}
            >
              <HealthGlyph state={h.state} className="mt-0.5 self-start" />
              <div className="min-w-0 flex-1">
                <div className="flex h-5 items-center gap-1.5">
                  <span className={cn("min-w-0 truncate text-[13px] font-medium", w.paused ? "text-fg-muted" : "text-fg")}>{w.name}</span>
                  {w.paused && <Pill icon={Pause}>{w.pausedBy === "user" ? "Paused" : w.pausedBy === "gone" ? "Gone" : "Auto-paused"}</Pill>}
                </div>
                <div className="truncate font-mono text-2xs text-fg-subtle">{host(w.url)}</div>
                <div className="mt-1 flex h-5 items-center gap-2">
                  <HealthDots dots={h.dots} slots={slots} onOpen={(id) => onOpenDelivery(w.id, id)} />
                  <Tip content={h.rate === null ? "No finished deliveries yet" : `${Math.round(h.rate * 100)}% of the last ${w.recent.length} succeeded`}>
                    <span className={cn("w-9 text-right font-mono text-2xs tabular-nums", h.state === "failing" ? "text-danger" : h.state === "degraded" ? "text-warning" : "text-fg-muted")}>{rateLabel(h.rate)}</span>
                  </Tip>
                  <span className="relative ml-auto h-6 w-14">
                    <span className="absolute inset-0 flex items-center justify-end whitespace-nowrap font-mono text-2xs text-fg-subtle transition-opacity duration-[calc(120ms*var(--k-dur,1))] group-focus-within/row:opacity-0 group-hover/row:opacity-0">
                      {w.recent.length ? ago(w.recent.at(-1)!.at, now).replace(" ago", "") : ""}
                    </span>
                    <span className="absolute inset-0 flex justify-end opacity-0 transition-opacity duration-[calc(120ms*var(--k-dur,1))] group-focus-within/row:opacity-100 group-hover/row:opacity-100">
                      <IconButton label="Send test" shortcut={["t"]} icon={Send} size="icon-sm" className="size-6" onClick={(e) => {
                          e.stopPropagation();
                          return sendTest(qc, w);
                        }}
                      />
                    </span>
                  </span>
                </div>
              </div>
            </div>
            <div className="px-2">
              <InlineResultView r={active ? undefined : tests[w.id]} onDismiss={() => dropTest(w.id)} compact />
            </div>
          </div>
        );
      })}
    </div>
  );
}

const rowCls = (active: boolean) =>
  cn(
    "relative flex cursor-default items-center gap-2.5 rounded-md px-2.5 py-2 outline-none select-none",
    "transition-[background-color,box-shadow,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-[0.99]",
    active ? "bg-tint/[0.07] shadow-[inset_0_0_0_1px_var(--color-line-strong)]" : "hover:bg-tint/[0.04]",
    "focus-visible:shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_60%,transparent)]",
  );

// ---------------------------------------------------------------- header

/** The selected webhook: what it is, its state and every action (each also in its context menu). */
export function EndpointHeader({ w }: { w: Webhook }) {
  const qc = useQueryClient();
  const presets = useHookSetting("ui.webhooks.resend_presets");
  const test = useHookUi((s) => s.tests[w.id]);
  const now = useNow(60_000);
  const until = w.prevSecretUntil && Date.parse(w.prevSecretUntil) > now ? w.prevSecretUntil : null;
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button here
    <div onContextMenu={(e) => openContextMenu(e, endpointMenu(qc, w))} className="rounded-lg bg-surface px-4 py-3 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-start gap-3">
        <div className="min-w-0 flex-1">
          <div className="flex h-6 items-center gap-2">
            <h2 className="min-w-0 truncate font-display text-base text-fg">{w.name}</h2>
            <FormatBadge format={w.format} effective={w.effectiveFormat} />
          </div>
          <div className="flex h-6 items-center gap-1">
            <span className="min-w-0 truncate font-mono text-xs text-fg-muted" title={w.url}>
              {w.url}
            </span>
            <CopyButton text={w.url} label="Copy URL" />
          </div>
          {w.description && <p className="line-clamp-2 text-xs text-fg-subtle">{w.description}</p>}
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          <Button size="sm" icon={Send} onClick={() => sendTest(qc, w)}>
            Send test
          </Button>
          {w.paused ? (
            <Button size="sm" icon={Play} onClick={() => resumeWebhook(qc, w)}>
              Resume
            </Button>
          ) : (
            <IconButton label="Pause" shortcut={["p"]} icon={Pause} size="icon-sm" variant="secondary" onClick={() => setHookUi({ pausing: w })} />
          )}
          <IconButton label="Edit" shortcut={["e"]} icon={Pencil} size="icon-sm" variant="secondary" onClick={() => openEditor(w)} />
          {usesSecret(w) && (
            <DropdownMenu
              align="end"
              trigger={<IconButton label="Signing secret" icon={KeyRound} size="icon-sm" variant="secondary" />}
              entries={[
                { kind: "item", label: "Show signing secret…", onSelect: () => void revealSecret(w) },
                { kind: "item", label: "Rotate secret…", onSelect: () => void rotateSecret(qc, w) },
              ]}
            />
          )}
          <DropdownMenu
            align="end"
            trigger={<IconButton label="More" icon={Ellipsis} size="icon-sm" variant="secondary" />}
            entries={[{ kind: "submenu", label: "Resend failed since", icon: RotateCw, items: resendItems(w, presets) }, { kind: "separator" }, ...endpointMenu(qc, w, { presets }).filter((e) => e.kind !== "submenu")]}
          />
        </div>
      </div>
      <div className="mt-2 flex flex-wrap items-center gap-1.5">
        <Pill title={w.events.join(", ")}>{w.events.includes("*") ? "Every event" : `${w.events.length} event pattern${w.events.length === 1 ? "" : "s"}`}</Pill>
        {!!w.environments?.length && <Pill>{`${w.environments.length} environment${w.environments.length === 1 ? "" : "s"}`}</Pill>}
        {!!w.headerNames?.length && <Pill icon={KeyRound} title={w.headerNames.join(", ")}>{`${w.headerNames.length} custom header${w.headerNames.length === 1 ? "" : "s"}`}</Pill>}
        {until && <Pill tone="warn" title="Both secrets sign every delivery until then">Old secret signs until {new Date(until).toLocaleString()}</Pill>}
        {w.failingSince && !w.paused && <Pill tone="danger" icon={CircleAlert}>Failing since {new Date(w.failingSince).toLocaleString()}</Pill>}
      </div>
      <AnimatePresence initial={false}>
        {w.paused && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={{ type: "spring", duration: 0.4, bounce: 0.2 }} className="overflow-hidden">
            <div className="mt-2 flex items-start gap-2 rounded-sm bg-tint/[0.04] px-2.5 py-2 text-xs">
              <CirclePause size={14} className="mt-px shrink-0 text-fg-muted" />
              <div className="min-w-0 flex-1 text-pretty text-fg-muted">
                <span className="font-medium text-fg">{PAUSED_BY_LABEL[w.pausedBy ?? "user"]}</span>
                {w.pausedAt && <span className="text-fg-subtle"> · {new Date(w.pausedAt).toLocaleString()}</span>}
                {w.pausedReason && <p>{w.pausedReason}</p>}
                <p className="text-fg-subtle">{w.pausedBy === "gone" ? "Fix the URL in Edit, then Resume." : "Resume to send new events again, then Resend failed to catch up on what was missed."}</p>
              </div>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
      <InlineResultView r={test} onDismiss={() => dropTest(w.id)} />
    </div>
  );
}
