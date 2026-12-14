// Which events a webhook gets: "Everything" (*), a toggle per catalog group
// (sent as "group.*" so future events of the group come along) and single
// types. Hovering or focusing a type previews its payload in the fixed-height
// box underneath (fixed so the sheet never jumps). Pattern logic is shared with
// the notification channels picker (../logic.ts).
import { Check, ChevronRight, Minus } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { coverage, covered, eventGroups, toggleAll, toggleEvent, toggleGroup, type Coverage } from "../logic";
import { envelopeOf, prettyJson } from "./logic";
import { Code } from "./parts";
import type { EffectiveFormat, WebhookEventType } from "./types";

const sevText = { info: "text-accent", warning: "text-warning", critical: "text-danger" } as const;

function Tick({ state }: { state: Coverage }) {
  return (
    <span
      aria-hidden
      className={cn(
        "grid size-4 shrink-0 place-items-center rounded-[5px] transition-[background-color,box-shadow] duration-[calc(140ms*var(--k-dur,1))] ease-out peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-accent",
        state === "none" ? "bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line-strong)]" : "bg-accent text-on-accent",
      )}
    >
      {state === "all" && <Check size={11} strokeWidth={3} className="k-rise" />}
      {state === "some" && <Minus size={11} strokeWidth={3} />}
    </span>
  );
}

export function EventPicker({
  value,
  onChange,
  events,
  format,
  invalid,
}: {
  value: string[];
  onChange: (v: string[]) => void;
  events: WebhookEventType[];
  format: EffectiveFormat;
  invalid?: boolean;
}) {
  const groups = eventGroups(events);
  const [open, setOpen] = useState<Set<string>>(() => new Set(groups.filter((g) => coverage(value, g.events) === "some").map((g) => g.group)));
  const [preview, setPreview] = useState<string | null>(null);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const everything = coverage(value, events);
  const extras = value.filter((p) => p !== "*" && !events.some((e) => covered([p], e.name)));
  const shown = events.find((e) => e.name === preview) ?? events.find((e) => covered(value, e.name)) ?? events[0];

  return (
    <div className="flex flex-col gap-2">
      <div className={cn("overflow-hidden rounded-md bg-surface-2/60 shadow-[0_0_0_1px_var(--color-line)]", invalid && "shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-danger)_70%,transparent)]")}>
        <label className="flex h-9 cursor-default items-center gap-2.5 border-b border-line px-3 text-[13px] hover:bg-tint/[0.03]">
          <input type="checkbox" className="peer sr-only" checked={everything === "all"} onChange={() => onChange(toggleAll(value, events))} />
          <Tick state={value.includes("*") ? "all" : everything} />
          <span className="font-medium text-fg">Everything</span>
          <span className="font-mono text-2xs text-fg-subtle">*</span>
          <span className="ml-auto text-2xs text-fg-subtle">includes event types added later</span>
        </label>
        <div className="max-h-64 overflow-y-auto">
          {groups.map((g) => {
            const state = coverage(value, g.events);
            const expanded = open.has(g.group);
            return (
              <div key={g.group} className="border-b border-line last:border-b-0">
                <div className="flex h-8 items-center gap-1 pr-3 pl-1.5 text-[13px] hover:bg-tint/[0.03]">
                  <button
                    type="button"
                    aria-label={expanded ? `Collapse ${g.group}` : `Expand ${g.group}`}
                    aria-expanded={expanded}
                    onClick={() => setOpen((s) => new Set(s.has(g.group) ? [...s].filter((x) => x !== g.group) : [...s, g.group]))}
                    className="grid size-6 place-items-center rounded-xs text-fg-subtle outline-none k-ring hover:text-fg"
                  >
                    <ChevronRight size={13} strokeWidth={2} className={cn("transition-transform duration-[calc(180ms*var(--k-dur,1))] ease-out", expanded && "rotate-90")} />
                  </button>
                  <label className="flex min-w-0 flex-1 cursor-default items-center gap-2.5">
                    <input type="checkbox" className="peer sr-only" checked={state === "all"} onChange={() => onChange(toggleGroup(value, g, events))} />
                    <Tick state={state} />
                    <span className="text-fg">{g.group}</span>
                    {g.pattern && <span className="font-mono text-2xs text-fg-subtle">{g.pattern}</span>}
                    <span className="ml-auto text-2xs text-fg-subtle tabular-nums">
                      {g.events.filter((e) => covered(value, e.name)).length}/{g.events.length}
                    </span>
                  </label>
                </div>
                <AnimatePresence initial={false}>
                  {expanded && (
                    <motion.div
                      initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
                      animate={{ height: "auto", opacity: 1 }}
                      exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
                      transition={spring}
                      className="overflow-hidden"
                    >
                      {g.events.map((e) => (
                        // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- hover/focus only previews the payload; the checkbox inside is the control
                        <label
                          key={e.name}
                          title={e.description}
                          onPointerEnter={() => setPreview(e.name)}
                          onFocus={() => setPreview(e.name)}
                          className={cn("flex h-8 cursor-default items-center gap-2.5 pr-3 pl-[38px] text-[13px] hover:bg-tint/[0.03]", shown?.name === e.name && "bg-tint/[0.03]")}
                        >
                          <input type="checkbox" className="peer sr-only" checked={covered(value, e.name)} onChange={() => onChange(toggleEvent(value, e.name, events))} />
                          <Tick state={covered(value, e.name) ? "all" : "none"} />
                          <span className="min-w-0 truncate text-fg-muted">{e.title}</span>
                          <span className="truncate font-mono text-2xs text-fg-subtle">{e.name}</span>
                          <span className={cn("ml-auto shrink-0 text-2xs", sevText[e.severity])}>{e.severity}</span>
                        </label>
                      ))}
                    </motion.div>
                  )}
                </AnimatePresence>
              </div>
            );
          })}
        </div>
        {extras.length > 0 && (
          <div className="flex flex-wrap items-center gap-1 border-t border-line px-3 py-2 text-2xs text-fg-subtle">
            Also:{" "}
            {extras.map((p) => (
              <button key={p} type="button" onClick={() => onChange(value.filter((x) => x !== p))} className="rounded-full bg-surface-3 px-1.5 font-mono text-fg-muted hover:text-fg" title="Remove">
                {p} ×
              </button>
            ))}
          </div>
        )}
      </div>
      {shown && (
        <div className="flex flex-col gap-1">
          <div className="flex h-5 items-center gap-2 text-2xs text-fg-subtle">
            <span>Example payload</span>
            <span className="font-mono text-fg-muted">{shown.name}</span>
            <span className="ml-auto truncate">{format === "standard" ? "Standard Webhooks envelope" : `${format === "slack" ? "Slack" : "Discord"} gets a chat message built from it`}</span>
          </div>
          <Code text={prettyJson(envelopeOf(shown.name, shown.example, "2026-12-13T09:41:00.000Z"))} className="h-40" maxH="max-h-40" />
        </div>
      )}
    </div>
  );
}
