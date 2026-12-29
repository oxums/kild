// An automation as the sentence it reads as. Every blue part opens a popover
// that edits just that part; closing it saves, Escape does not. One that cannot
// be saved yet stays open and says why. The rows, the detail and the editor all
// show this one.
import { Popover } from "@base-ui/react/popover";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { popupClass } from "@/screens/doctor-parts";
import { Button } from "@/ui/button";
import type { AutomationTrigger } from "./api";
import { draftErrors, ofErrors, sentence, triggerProblem, whenSegs, type Ctx, type Draft, type DraftTrigger, type Part, type Seg } from "./logic";
import { EnvironmentsPicker, EventsPicker, IncomingAddress, RepoFields, ScheduleEditor, SdkErrors, WhatFields } from "./pickers";

/** What the pickers offer: Ctx, and the repositories used here before. */
export interface PickCtx extends Ctx {
  repos: readonly string[];
}

interface Props {
  d: Draft;
  ctx: PickCtx;
  /** The other automations' names. */
  taken: readonly string[];
  /** The version of the automation d was read from. */
  version?: number;
  /** seen: the version when the person opened the part they changed. */
  onSave(next: Draft, seen?: number): void;
}

/** Whether a part is open with something typed that cannot be saved yet: what is around it stays open too. */
export const unsavedPart = () => !!document.querySelector("[data-unsaved-part]");

/** only: just what starts it, by index (the editor's list of triggers). */
export function Sentence({ d, ctx, taken, version, onSave, only, className }: Props & { only?: number; className?: string }) {
  const segs = only === undefined ? sentence(d, ctx) : whenSegs([d.triggers[only]!], ctx, only);
  return (
    <span className={cn("text-pretty text-fg-muted", className)}>
      {segs.map((s) => (typeof s === "string" ? s : <Editable key={`${s.part}${s.trigger ?? ""}`} s={s} d={d} ctx={ctx} taken={taken} version={version} onSave={onSave} />))}
    </span>
  );
}

const TITLE: Record<Part, string> = { event: "What starts it", env: "Where it happens", schedule: "When it runs", incoming: "Its address", action: "What it does", repo: "Where it works" };

function Editable({ s, d, ctx, taken, version, onSave }: { s: Exclude<Seg, string> } & Props) {
  const [open, setOpen] = useState(false);
  // Only what this popover changed: what someone else changes meanwhile stays theirs.
  const [fields, setFields] = useState<Partial<Draft>>({});
  const [trigger, setTrigger] = useState<DraftTrigger>();
  const [seen, setSeen] = useState(version);
  /** How often closing it was refused since it opened. */
  const [refused, setRefused] = useState(0);
  const t = trigger ?? (s.trigger === undefined ? undefined : d.triggers[s.trigger]);
  const cur = { ...d, ...fields };
  const errors = draftErrors(cur, taken);
  // Where it happens can be chosen before what happens.
  const wrong = s.part === "env" ? "" : t ? triggerProblem(t) : s.part === "action" ? errors.name || errors.prompt : errors.repository;
  const dirty = !!trigger || Object.keys(fields).length > 0;
  const setT = (p: Partial<AutomationTrigger>) => t && setTrigger({ ...t, ...p });
  const patch = (p: Partial<Draft>) => setFields((f) => ({ ...f, ...p }));

  const toggle = (o: boolean, keep = true) => {
    if (o) {
      setFields({});
      setTrigger(undefined);
      setSeen(version);
      setRefused(0);
    } else if (keep && dirty) {
      if (wrong) return setRefused((n) => n + 1);
      onSave({ ...cur, triggers: trigger ? d.triggers.map((x) => (x.key === trigger.key ? trigger : x)) : d.triggers }, seen);
    }
    setOpen(o);
  };

  return (
    <Popover.Root open={open} onOpenChange={(o, e) => toggle(o, e.reason !== "escape-key")}>
      <Popover.Trigger
        render={
          <button
            type="button"
            aria-label={`${TITLE[s.part]}: ${s.text}`}
            className={cn(
              "inline rounded-xs text-left font-medium underline decoration-dotted underline-offset-[3px] outline-none transition-[color,text-decoration-color,background-color] duration-[calc(140ms*var(--k-dur,1))] ease-out k-ring",
              s.empty ? "text-warning decoration-warning/50 hover:decoration-warning" : "text-accent decoration-accent/40 hover:decoration-accent data-popup-open:bg-accent/12",
            )}
          />
        }
      >
        {s.text}
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Positioner side="bottom" align="start" sideOffset={6} collisionPadding={12} className="z-50">
          <Popover.Popup data-unsaved-part={(dirty && !!wrong) || undefined} className={cn(popupClass, "flex w-[min(24rem,calc(100vw-24px))] flex-col gap-3 text-[13px] text-fg")} onContextMenu={(e) => e.stopPropagation()}>
            <Popover.Title className="text-xs font-medium text-fg-muted">{TITLE[s.part]}</Popover.Title>
            {s.part === "event" && t && <EventsPicker value={t.events ?? []} events={ctx.events} onChange={(events) => setT({ events })} />}
            {s.part === "event" && t && ofErrors(t) && <SdkErrors value={!!t.sdkErrors} onChange={(sdkErrors) => setT({ sdkErrors })} />}
            {s.part === "env" && t && <EnvironmentsPicker value={t.environments ?? []} envs={ctx.envs} onChange={(environments) => setT({ environments })} />}
            {s.part === "schedule" && t && <ScheduleEditor value={t} onChange={setT} />}
            {s.part === "incoming" && t && <IncomingAddress t={t} />}
            {s.part === "action" && <WhatFields d={cur} errors={dirty ? errors : {}} onChange={patch} />}
            {s.part === "repo" && <RepoFields d={cur} repos={ctx.repos} errors={dirty ? errors : {}} onChange={patch} />}
            {/* Two lines are kept for what is wrong, so saying it moves nothing. */}
            <div className="flex min-h-8 items-center justify-end gap-2">
              <span key={refused} className={cn("min-w-0 flex-1 text-2xs leading-4 text-pretty", refused && wrong ? "k-shake text-danger" : "text-fg-subtle")} role={refused ? "alert" : undefined} aria-live="polite">
                {refused || s.part === "event" ? wrong : ""}
              </span>
              {s.part !== "incoming" && (
                <Button size="xs" variant="ghost" onClick={() => toggle(false, false)}>
                  Cancel
                </Button>
              )}
              <Button size="xs" variant="primary" disabled={!!wrong && dirty} onClick={() => toggle(false)}>
                Done
              </Button>
            </div>
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}
