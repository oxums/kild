// The log toolbar's two filters, drawn like the app's menus. Levels: click one to
// see it alone, more to add them (Chrome DevTools' console levels, with counts).
// Time: a preset closes the popup, as in Grafana. Either end of a range is typed or
// pasted from a log line (Kibana's picker takes both), or picked in the browser's calendar.
import { Popover } from "@base-ui/react/popover";
import { CalendarDays, Check } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useRef, useState, type KeyboardEvent, type ReactElement, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { moveFocus } from "@/notify/parts";
import { useSetting } from "@/settings/store";
import { IconButton } from "@/ui/button";
import { editableTime, LEVELS, parseDuration, parseWhen, presetLabel, timeText, type Level, type LogFilter, type TimeFilter } from "./filter";

export const LEVEL_STYLE: Record<Level, { label: string; text: string; dot: string; bar: string }> = {
  error: { label: "Error", text: "text-crashed", dot: "bg-crashed", bar: "bg-crashed" },
  warn: { label: "Warn", text: "text-warning", dot: "bg-warning", bar: "bg-warning" },
  info: { label: "Info", text: "text-fg", dot: "bg-fg-muted", bar: "bg-transparent" },
  debug: { label: "Debug", text: "text-fg-subtle", dot: "bg-fg-faint", bar: "bg-transparent" },
};

const popupClass = cn(
  "origin-(--transform-origin) rounded-md border border-line bg-overlay p-1 shadow-pop outline-none backdrop-blur-xl backdrop-saturate-150",
  "transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-out",
  "data-starting-style:scale-[0.96] data-starting-style:opacity-0 data-ending-style:scale-[0.98] data-ending-style:opacity-0 data-ending-style:duration-[calc(120ms*var(--k-dur,1))]",
);

function Pop({ trigger, label, width, children }: { trigger: ReactElement; label: string; width: string; children: (close: () => void) => ReactNode }) {
  const [open, setOpen] = useState(false);
  return (
    <Popover.Root open={open} onOpenChange={setOpen}>
      <Popover.Trigger render={trigger} />
      <Popover.Portal>
        <Popover.Positioner side="bottom" align="end" sideOffset={6} collisionPadding={12} className="z-50">
          <Popover.Popup aria-label={label} className={cn(popupClass, width)}>
            {children(() => setOpen(false))}
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}

function List({ label, multi, children }: { label: string; multi?: boolean; children: ReactNode }) {
  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a select cannot hold these rows
    <div role="listbox" tabIndex={-1} aria-label={label} aria-multiselectable={multi} className="flex flex-col outline-none" onKeyDown={(e: KeyboardEvent<HTMLElement>) => moveFocus(e.currentTarget, e.key) && e.preventDefault()}>
      {children}
    </div>
  );
}

/** One choice. The tick has its own place, so choosing moves nothing. */
function Row({ on, quiet, dot, count, onClick, children }: { on: boolean; quiet?: boolean; dot?: string; count?: number; onClick: () => void; children: ReactNode }) {
  const spring = useSpring("snappy");
  return (
    <button
      type="button"
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- as above
      role="option"
      aria-selected={on}
      onClick={onClick}
      className={cn(
        "k-ring flex h-7 items-center gap-2 rounded-sm px-2 text-left text-[13px] leading-5 transition-[background-color,color] duration-[calc(120ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.08] hover:text-fg active:bg-tint/[0.12]",
        quiet ? "text-fg-subtle" : "text-fg",
      )}
    >
      {dot && <span className={cn("size-2 shrink-0 rounded-full", dot)} />}
      <span className="min-w-0 flex-1 truncate">{children}</span>
      {count !== undefined && <span className={cn("font-mono text-2xs tabular", count ? "text-fg-muted" : "text-fg-faint")}>{count.toLocaleString()}</span>}
      <span aria-hidden className="grid size-3.5 shrink-0 place-items-center">
        <AnimatePresence initial={false}>
          {on && (
            <motion.span key="on" initial={{ scale: 0.4, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: 0.4, opacity: 0 }} transition={spring}>
              <Check size={14} strokeWidth={2.2} />
            </motion.span>
          )}
        </AnimatePresence>
      </span>
    </button>
  );
}

const line = <hr className="mx-2 my-1 h-px border-0 bg-line" />;

type SetFilter = (next: Partial<LogFilter>) => void;

export function LevelPopover({ f, counts, set, children }: { f: LogFilter; counts: Record<Level, number>; set: SetFilter; children: ReactElement }) {
  const toggle = (l: Level) => {
    const next = LEVELS.filter((x) => (x === l) !== f.levels.includes(x));
    set({ levels: next.length === LEVELS.length ? [] : next });
  };
  const all = !f.levels.length;
  return (
    <Pop trigger={children} label="Levels" width="w-52">
      {() => (
        <List label="Levels" multi>
          <Row on={all} count={LEVELS.reduce((n, l) => n + counts[l], 0)} onClick={() => set({ levels: [] })}>
            All levels
          </Row>
          {line}
          {LEVELS.map((l) => (
            <Row key={l} on={f.levels.includes(l)} quiet={!all && !f.levels.includes(l)} dot={LEVEL_STYLE[l].dot} count={counts[l]} onClick={() => toggle(l)}>
              {LEVEL_STYLE[l].label}
            </Row>
          ))}
        </List>
      )}
    </Pop>
  );
}

/** One end of the range. Shows the time as people write it, and turns into digits to edit when it has the focus. */
function End({ label, empty, value, onChange }: { label: string; empty: string; value?: number; onChange: (v?: number) => void }) {
  const id = useId();
  const native = useRef<HTMLInputElement>(null);
  const spring = useSpring("snappy");
  const [draft, setDraft] = useState<string | null>(null);
  const [bad, setBad] = useState(false);
  const commit = () => {
    if (draft === null) return;
    const v = parseWhen(draft, Date.now(), label === "To");
    setBad(v === null);
    if (v === null) return;
    setDraft(null);
    if (draft !== editableTime(value)) onChange(v);
  };
  return (
    <div>
      <div
        className={cn(
          "relative flex h-8 items-center rounded-sm pr-0.5 pl-2 transition-[background-color,box-shadow] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.05] focus-within:bg-tint/[0.06] focus-within:shadow-[inset_0_0_0_1px_var(--color-line-strong)]",
          bad && "shadow-[inset_0_0_0_1px_var(--color-danger)] focus-within:shadow-[inset_0_0_0_1px_var(--color-danger)]",
        )}
      >
        <label htmlFor={id} className="w-11 shrink-0 text-[13px] text-fg-subtle">
          {label}
        </label>
        <input
          id={id}
          type="text"
          autoComplete="off"
          spellCheck={false}
          placeholder={empty}
          aria-invalid={bad || undefined}
          aria-describedby={bad ? `${id}-why` : undefined}
          value={draft ?? (value === undefined ? "" : timeText(value))}
          onFocus={(e) => {
            const el = e.currentTarget;
            setDraft((d) => d ?? editableTime(value));
            requestAnimationFrame(() => el.select());
          }}
          onChange={(e) => {
            setDraft(e.target.value);
            setBad(false);
          }}
          onBlur={commit}
          onKeyDown={(e) => {
            if (e.key !== "Enter") return;
            e.preventDefault();
            commit();
          }}
          className="h-full min-w-0 flex-1 bg-transparent text-[13px] text-fg tabular outline-none placeholder:text-fg-subtle"
        />
        <input
          ref={native}
          type="datetime-local"
          step={1}
          tabIndex={-1}
          aria-hidden
          value={editableTime(value).replace(" ", "T")}
          onChange={(e) => {
            setDraft(null);
            setBad(false);
            onChange(e.target.value ? new Date(e.target.value).getTime() : undefined);
          }}
          className="pointer-events-none absolute right-0 bottom-0 h-full w-8 opacity-0"
        />
        <IconButton
          label="Pick a day"
          size="icon-sm"
          icon={CalendarDays}
          onClick={() => {
            try {
              native.current?.showPicker();
            } catch {
              native.current?.focus(); // no picker in this browser: its own field takes the date
            }
          }}
        />
      </div>
      <AnimatePresence initial={false}>
        {bad && (
          <motion.p id={`${id}-why`} role="alert" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden px-2 text-2xs text-danger">
            <span className="block py-1">
              Not a time. Try 14:30, 10m ago <span className="whitespace-nowrap">or 2026-12-30 14:30.</span>
            </span>
          </motion.p>
        )}
      </AnimatePresence>
    </div>
  );
}

export function TimePopover({ f, set, hasDeployment, children }: { f: LogFilter; set: SetFilter; hasDeployment: boolean; children: ReactElement }) {
  const presets = useSetting("ui.logs.time_presets")
    .split(",")
    .map((s) => s.trim())
    .filter((s) => Number.isFinite(parseDuration(s)));
  if (hasDeployment) presets.push("deployment");
  const range = f.time?.kind === "range" ? f.time : undefined;
  const between = (from?: number, until?: number) => {
    const back = from !== undefined && until !== undefined && from > until;
    set({ time: from === undefined && until === undefined ? undefined : { kind: "range", from: back ? until : from, until: back ? from : until } });
  };
  return (
    <Pop trigger={children} label="Time range" width="w-60">
      {(close) => {
        const pick = (time?: TimeFilter) => {
          set({ time });
          close();
        };
        return (
          <>
            <List label="Time range">
              <Row on={!f.time} onClick={() => pick()}>
                Any time
              </Row>
              {presets.map((preset) => (
                <Row key={preset} on={f.time?.kind === "preset" && f.time.preset === preset} onClick={() => pick({ kind: "preset", preset })}>
                  {presetLabel(preset)}
                </Row>
              ))}
            </List>
            {line}
            <End label="From" empty="The start" value={range?.from} onChange={(v) => between(v, range?.until)} />
            <End label="To" empty="Now" value={range?.until} onChange={(v) => between(range?.from, v)} />
          </>
        );
      }}
    </Pop>
  );
}
