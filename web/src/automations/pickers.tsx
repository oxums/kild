// What opens behind the blue parts of a sentence: the events, the environments,
// a schedule, what the agent does and in which repository. Each edits a draft;
// Sentence saves it when the popover closes.
import { Check, Copy, Minus } from "lucide-react";
import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { nextRunsIn, until, zoneOr } from "@/backups/logic";
import { explainCron } from "@/forms/cron";
import { cn } from "@/lib/cn";
import { coverage, covered, eventGroups, toggleEvent, toggleGroup, type Coverage } from "@/notify/logic";
import { useSetting } from "@/settings/store";
import { useNow } from "@/traces/parts";
import { AutocompleteInput } from "@/ui/autocomplete";
import { Button } from "@/ui/button";
import { Field, Input, SearchInput, Textarea } from "@/ui/input";
import { Switch } from "@/ui/switch";
import type { AutomationTrigger, WebhookEventType } from "./api";
import { scheduleWords, triggerProblem, withoutStar, type Draft, type DraftErrors } from "./logic";
import { copy } from "./ops";

const box = "overflow-y-auto rounded-md bg-surface-2/60 shadow-[0_0_0_1px_var(--color-line)]";
const line = "flex min-h-8 cursor-default items-center gap-2.5 px-3 py-1 text-[13px] hover:bg-tint/[0.04]";

function CheckRow({ state, onChange, className, children }: { state: Coverage; onChange(): void; className?: string; children: ReactNode }) {
  return (
    <label className={cn(line, className)}>
      <input type="checkbox" className="peer sr-only" checked={state === "all"} aria-checked={state === "some" ? "mixed" : undefined} onChange={onChange} />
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
      {children}
    </label>
  );
}

/** Under the events, once one of them is about errors. */
export function SdkErrors({ value, onChange }: { value: boolean; onChange(v: boolean): void }) {
  const id = useId();
  return (
    <div className="k-rise flex items-center gap-3 px-1">
      <label htmlFor={id} className="min-w-0 flex-1">
        <span className="block text-[13px] leading-5 text-fg">Also errors that only an SDK sent</span>
        <span className="block text-2xs leading-4 text-pretty text-fg-subtle">Anybody can send those, and every start costs money.</span>
      </label>
      <Switch id={id} checked={value} onCheckedChange={onChange} />
    </div>
  );
}

export function EventsPicker({ value, events, onChange }: { value: string[]; events: WebhookEventType[]; onChange(v: string[]): void }) {
  const [q, setQ] = useState("");
  const list = useRef<HTMLDivElement>(null);
  // Opens where the first chosen event is: the list is longer than its box.
  useEffect(() => {
    const chosen = list.current?.querySelector("input:checked")?.closest("label");
    if (chosen) list.current!.scrollTop = chosen.offsetTop - 36; // with part of the row before it, so it is seen that there is more above
  }, []);
  const find = q.trim().toLowerCase();
  const set = (v: string[]) => onChange(withoutStar(v, events));
  const groups = eventGroups(events)
    .map((g) => ({ g, shown: find ? g.events.filter((e) => `${e.name} ${e.title} ${e.description} ${g.group}`.toLowerCase().includes(find)) : g.events }))
    .filter((x) => x.shown.length);
  return (
    <div className="flex flex-col gap-2">
      <SearchInput value={q} onChange={setQ} placeholder="Find an event" />
      {/* One height, whatever is found: the popover never jumps while you type. */}
      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a <fieldset> does not scroll like a box */}
      <div ref={list} className={cn(box, "relative h-72")} role="group" aria-label="Events">
        {!groups.length && <p className="px-3 py-6 text-center text-xs text-pretty text-fg-subtle">No event is called that. Try deployment, alert or backup.</p>}
        {groups.map(({ g, shown }) => (
          <div key={g.group} className="border-b border-line last:border-b-0">
            <CheckRow state={coverage(value, g.events)} onChange={() => set(toggleGroup(value, g, events))}>
              <span className="font-medium text-fg">{g.group}</span>
              <span className="truncate text-2xs text-fg-subtle">{g.pattern ? "all of them, also ones added later" : "all of them"}</span>
            </CheckRow>
            {shown.map((e) => (
              <CheckRow key={e.name} className="pl-8" state={covered(value, e.name) ? "all" : "none"} onChange={() => set(toggleEvent(value, e.name, events))}>
                <span className="min-w-0 py-0.5">
                  <span className="block truncate text-fg">{e.title}</span>
                  <span className="block truncate text-2xs leading-4 text-fg-subtle">{e.description}</span>
                </span>
              </CheckRow>
            ))}
          </div>
        ))}
      </div>
    </div>
  );
}

export function EnvironmentsPicker({ value, envs, onChange }: { value: string[]; envs: { id: string; name: string }[]; onChange(v: string[]): void }) {
  const gone = value.filter((id) => !envs.some((e) => e.id === id));
  const toggle = (id: string) => onChange(value.includes(id) ? value.filter((x) => x !== id) : [...value, id]);
  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a <fieldset> does not scroll like a box
    <div className={cn(box, "max-h-72")} role="group" aria-label="Environments">
      <CheckRow state={value.length ? "none" : "all"} onChange={() => onChange([])} className="border-b border-line">
        <span className="font-medium text-fg">Any environment</span>
        <span className="text-2xs text-fg-subtle">previews too</span>
      </CheckRow>
      {envs.map((e) => (
        <CheckRow key={e.id} state={value.includes(e.id) ? "all" : "none"} onChange={() => toggle(e.id)}>
          <span className="truncate text-fg">{e.name}</span>
        </CheckRow>
      ))}
      {gone.map((id) => (
        <CheckRow key={id} state="all" onChange={() => toggle(id)}>
          <span className="truncate text-fg-muted">A deleted environment</span>
          <span className="truncate font-mono text-2xs text-fg-subtle">{id}</span>
        </CheckRow>
      ))}
    </div>
  );
}

const ZONES: readonly string[] = ["UTC", ...Intl.supportedValuesOf("timeZone").filter((z) => z !== "UTC")];

export function ScheduleEditor({ value, onChange }: { value: AutomationTrigger; onChange(t: AutomationTrigger): void }) {
  const id = useId();
  const now = useNow();
  const presets = useSetting("ui.forms.cron.presets");
  const count = useSetting("ui.forms.cron.preview_count");
  const schedule = value.schedule ?? "";
  const zone = zoneOr(value.timezone?.trim());
  const wrong = triggerProblem(value);
  const e = explainCron(schedule);
  const next = e.ok && !wrong ? nextRunsIn(e.cron, new Date(now), count, zone) : [];
  const when = new Intl.DateTimeFormat(undefined, { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", hourCycle: "h23", timeZone: zone });
  return (
    <div className="flex flex-col gap-2.5">
      <fieldset className="flex flex-wrap gap-1" aria-label="Presets">
        {presets
          .split(",")
          .map((p) => p.trim())
          .filter((p) => explainCron(p).ok)
          .map((p) => (
            <button
              key={p}
              type="button"
              aria-pressed={p === schedule}
              onClick={() => onChange({ ...value, schedule: p })}
              className={cn(
                "h-6 rounded-full px-2 text-2xs font-medium outline-none transition-[background-color,color,scale,box-shadow] duration-150 ease-out active:scale-[0.96] k-ring",
                p === schedule ? "bg-accent/16 text-accent shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_40%,transparent)]" : "bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)] hover:text-fg",
              )}
            >
              {scheduleWords({ schedule: p }).replace(/, UTC$/, "")}
            </button>
          ))}
      </fieldset>
      <div className="grid grid-cols-2 gap-2">
        <Field label="Schedule" htmlFor={`${id}c`} hint="Minute, hour, day, month, weekday.">
          <Input id={`${id}c`} mono spellCheck={false} autoComplete="off" placeholder="0 9 * * 1" value={schedule} aria-invalid={!!wrong || undefined} onChange={(ev) => onChange({ ...value, schedule: ev.target.value })} />
        </Field>
        <Field label="Time zone" htmlFor={`${id}z`} hint="Empty: UTC.">
          <AutocompleteInput id={`${id}z`} mono placeholder="UTC" value={value.timezone ?? ""} items={ZONES} onChange={(timezone) => onChange({ ...value, timezone })} />
        </Field>
      </div>
      {/* Room for the longest answer, so typing moves nothing. */}
      <div className="flex flex-col text-2xs" style={{ minHeight: (count + 1) * 20 }} aria-live="polite">
        <span className={cn("leading-5", wrong ? "text-danger" : "text-fg-muted")}>{wrong || scheduleWords(value)}</span>
        {next.map((d) => (
          <span key={d.getTime()} className="tabular flex h-5 items-center gap-2 text-fg-subtle">
            {when.format(d)}
            <span className="text-fg-faint">{until(d.getTime() - now)}</span>
          </span>
        ))}
      </div>
    </div>
  );
}

/** The two fields that say what the agent does. */
export function WhatFields({ d, errors, onChange }: { d: Draft; errors: DraftErrors; onChange(p: Partial<Draft>): void }) {
  const id = useId();
  return (
    <>
      <Field label="Name" htmlFor={`${id}n`} hint="What it does, in a few words. Also the title of its pull requests." error={errors.name}>
        <Input id={`${id}n`} value={d.name} placeholder="Fix a failed deployment" autoComplete="off" onChange={(e) => onChange({ name: e.target.value })} />
      </Field>
      <Field label="What the agent should do" htmlFor={`${id}p`} hint="As you would tell a colleague. What started it comes along on its own, as data." error={errors.prompt}>
        <Textarea id={`${id}p`} rows={6} className="max-h-72" value={d.prompt} maxLength={20_000} placeholder="Find out why it failed and fix it with the smallest change that works." onChange={(e) => onChange({ prompt: e.target.value })} />
      </Field>
    </>
  );
}

export function RepoFields({ d, repos, errors, onChange }: { d: Draft; repos: readonly string[]; errors: DraftErrors; onChange(p: Partial<Draft>): void }) {
  const id = useId();
  return (
    <div className="grid grid-cols-[1fr_9rem] gap-3">
      <Field label="Repository" htmlFor={`${id}r`} hint="owner/name or a URL." error={errors.repository}>
        <AutocompleteInput id={`${id}r`} value={d.repository} items={repos} placeholder="acme/web" onChange={(repository) => onChange({ repository })} />
      </Field>
      <Field label="Base branch" htmlFor={`${id}b`} hint="Empty: the default.">
        <Input id={`${id}b`} value={d.baseBranch} placeholder="main" spellCheck={false} autoComplete="off" onChange={(e) => onChange({ baseBranch: e.target.value })} />
      </Field>
    </div>
  );
}

/** An incoming trigger has nothing to choose: its address, or when it gets one. */
export function IncomingAddress({ t }: { t: AutomationTrigger }) {
  const url = t.path && location.origin + t.path;
  if (!url) return <p className="text-xs text-pretty text-fg-muted">It gets an address and a secret of its own when you save.</p>;
  return (
    <div className="flex flex-col gap-1.5">
      <p className="text-xs text-pretty text-fg-muted">A POST to this address starts it, signed as Standard Webhooks describes.</p>
      <div className="flex h-8 items-center gap-1 rounded-sm bg-canvas pr-1 pl-2.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <code className="min-w-0 flex-1 truncate font-mono text-2xs text-fg select-all">{url}</code>
        <Button size="xs" variant="ghost" icon={Copy} onClick={() => copy(url, "the address")}>
          Copy
        </Button>
      </div>
    </div>
  );
}
