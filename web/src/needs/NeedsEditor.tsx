// What a machine needs to have (D514), as rows that read as sentences: needs, all
// of which count, and wishes, of which the first that makes a difference decides.
// Below them it says at once how many nodes fit now, and why the others do not.
// The same editor for router rules, steps, crons and Where it runs.
//
// Research: a row per condition whose operators and values follow from its field
// (Dynatrace's filter field, ServiceNow's condition builder, and the rules of the
// build cache here: ../cache/layers/RulesTab). Every row is whole from the start,
// so nothing is half done: a name is picked in the menu that adds it, an amount
// starts with a setting. What is sorted by dragging moves with the arrow keys and
// from its menu too (WCAG 2.2, 2.5.7 Dragging Movements).
import { ArrowDown, ArrowUp, Box, CircleCheck, Cpu, Gauge, GripVertical, HardDrive, ListOrdered, MapPin, MemoryStick, Plus, Server, Tag, Trash2, X, Zap, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion, Reorder, useDragControls } from "motion/react";
import { useId, useState, type KeyboardEvent, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { passFocus } from "@/lib/focus";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { AutocompleteInput } from "@/ui/autocomplete";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Disclosure } from "@/ui/disclosure";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Select } from "@/ui/select";
import type { Measurement, Need, NeedOptions, Needs, NeedType, Scope, Wish } from "./api";
import { FitLine } from "./FitLine";
import { amountOf, boundsOf, keyed, listOf, MEASURES, namesOf, OF_STEPS, readCount, readPercent, readSize, same, tidy, TYPES, wordsOf, type Bound, type Read, type Row } from "./logic";
import { useKnown, type Known } from "./queries";

const ICONS: Record<NeedType, LucideIcon> = { ram: MemoryStick, cpu: Cpu, gpu: Zap, disk: HardDrive, load: Gauge, node: Server, region: MapPin, label: Tag, near: Box, step: CircleCheck };
const READ_ONLY = "You may not change this";

export interface NeedsEditorProps {
  value: Needs;
  onChange(v: Needs): void;
  /** Whose services and volumes there are, and for which service nodes are looked for. */
  scope?: Scope;
  /** Without them there are only needs. */
  wishes?: boolean;
  /** Of these options, which can be changed here. */
  options?: readonly (keyof NeedOptions)[];
  /** Earlier steps by name, where there are some. */
  steps?: readonly string[];
  /** Part of a longer form: nodes are only named once something is asked for, and which is the best is not said, as others decide that. */
  quiet?: boolean;
  disabled?: boolean;
}

export function NeedsEditor({ value, onChange, scope = {}, wishes = true, options = ["default", "resourcesFreeType", "significant"], steps, quiet, disabled }: NeedsEditorProps) {
  const spring = useSpring("snappy");
  const known = useKnown(scope.environment);
  const add = useNewNeeds(known, steps);
  const required = value.required ?? [];
  const prefers = value.prefers ?? [];
  const set = (p: Partial<Needs>) => onChange(tidy({ ...value, ...p }) ?? {});
  const setRequired = (r: Need[]) => set({ required: r });
  const setPrefers = (p: Wish[]) => set({ prefers: p });
  const measures = (Object.keys(MEASURES) as Measurement[]).filter((m) => steps || !OF_STEPS.includes(m));
  const row = { known, steps, measures, disabled };
  return (
    <div className="flex flex-col gap-3 text-[13px]">
      <List
        title="Has to have"
        note="all of it"
        none="Any node will do"
        list={required}
        onChange={setRequired}
        disabled={disabled}
        entries={() => add((n) => setRequired([...required, n]))}
        row={(v, change, remove) => <NeedRow v={v} onChange={change} onRemove={remove} {...row} />}
        more={wishes ? (v, i) => [{ kind: "item", label: "Only a wish", icon: ListOrdered, disabled: disabled ? READ_ONLY : false, onSelect: () => set({ required: required.filter((_, j) => j !== i), prefers: [...prefers, v] }) }] : undefined}
      />
      {wishes && (
        <List
          title="Better with"
          note="first real difference decides"
          none="All that fit are as good"
          sorted
          list={prefers}
          onChange={setPrefers}
          disabled={disabled}
          entries={() => [
            ...measures.map((m): MenuEntry => ({ kind: "item", label: MEASURES[m], disabled: prefers.includes(m) ? "It is in the list" : false, onSelect: () => setPrefers([...prefers, m]) })),
            { kind: "separator" },
            { kind: "submenu", label: "If possible", icon: CircleCheck, items: add((n) => setPrefers([...prefers, n])) },
          ]}
          row={(v, change, remove) =>
            typeof v === "string" ? (
              <Token<Measurement> label="What is compared" disabled={disabled} value={v} onChange={change} items={measures.filter((m) => m === v || !prefers.includes(m)).map((m) => ({ value: m, label: MEASURES[m] }))} />
            ) : (
              <NeedRow v={v} onChange={change} onRemove={remove} {...row} />
            )
          }
          more={(v, i) => (typeof v === "string" ? [] : [{ kind: "item", label: "It has to", icon: CircleCheck, disabled: disabled ? READ_ONLY : false, onSelect: () => set({ prefers: prefers.filter((_, j) => j !== i), required: [...required, v] }) }])}
        />
      )}
      {options.length > 0 && <Options value={value.preferOptions ?? {}} onChange={(o) => set({ preferOptions: tidy(o) })} which={options} steps={!!steps} disabled={disabled} />}
      {quiet ? (
        <AnimatePresence initial={false}>
          {required.length > 0 && (
            <motion.div key="fit" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
              <FitLine needs={value} scope={scope} rows={known.count} quiet />
            </motion.div>
          )}
        </AnimatePresence>
      ) : (
        <FitLine needs={value} scope={scope} rows={known.count} />
      )}
    </div>
  );
}

/** The menu that adds a need. What needs a name has the names behind it. */
function useNewNeeds(known: Known, steps?: readonly string[]) {
  const { memory, cores, disk, load } = useStarts();
  return (onAdd: (n: Need) => void): MenuEntry[] => {
    const one = (n: Need): MenuEntry => ({ kind: "item", label: TYPES[n.type], icon: ICONS[n.type], onSelect: () => onAdd(n) });
    const named = (type: NeedType, names: readonly string[], none: string, of: (name: string) => Need): MenuEntry => ({
      kind: "submenu",
      label: TYPES[type],
      icon: ICONS[type],
      disabled: names.length ? false : none,
      items: names.map((x) => ({ kind: "item", label: x, onSelect: () => onAdd(of(x)) })),
    });
    return [
      one({ type: "ram", amount: `${memory}+` }),
      one({ type: "cpu", cores: `${cores}+` }),
      one({ type: "gpu" }),
      one({ type: "disk", free: `${disk}+` }),
      one({ type: "load", below: load }),
      { kind: "separator" },
      named("label", known.labels, "No node has a label yet. Give it one in its menu on the Nodes page", (x) => ({ type: "label", is: x })),
      named("region", known.regions, "No node has a region yet. Give it one in its menu on the Nodes page", (x) => ({ type: "region", is: x })),
      named("node", known.nodes, "There is only this server", (x) => ({ type: "node", is: x })),
      ...(known.services.length + known.volumes.length ? [named("near", [...known.services, ...known.volumes], "", (x) => ({ type: "near", service: x }))] : []),
      ...(steps ? [named("step", steps, "There is no step before this one", (x) => ({ type: "step", same: x }))] : []),
    ];
  };
}

// ---------------------------------------------------------------- lists

interface ListProps<T extends Wish> {
  title: string;
  note: string;
  none: string;
  sorted?: boolean;
  list: readonly T[];
  onChange(v: T[]): void;
  disabled?: boolean;
  entries(): MenuEntry[];
  row(v: T, change: (v: T) => void, remove: () => void): ReactNode;
  more?(v: T, i: number): MenuEntry[];
}

function List<T extends Wish>({ title, note, none, sorted, list, onChange, disabled, entries, row, more }: ListProps<T>) {
  const id = useId();
  const spring = useSpring("snappy");
  const [held, setHeld] = useState<Row<T>[]>(() => keyed(list));
  let rows = held;
  if (!same(held.map((r) => r.v), list)) setHeld((rows = keyed(list, held)));
  const put = (next: readonly Row<T>[]) => {
    setHeld([...next]);
    onChange(next.map((r) => r.v));
  };
  const remove = (r: Row<T>) => {
    put(rows.filter((x) => x.id !== r.id));
    requestAnimationFrame(() => document.getElementById(`${id}-add`)?.focus({ preventScroll: true })); // its own buttons are gone
  };
  const move = (i: number, to: number) => {
    const next = [...rows];
    next.splice(to, 0, ...next.splice(i, 1));
    put(next);
  };
  return (
    <section aria-labelledby={id} className="rounded-lg bg-surface-2 px-3 shadow-[0_0_0_1px_var(--color-line)]">
      <header className="flex h-10 items-center gap-2">
        <h3 id={id} className="shrink-0 text-xs font-medium text-fg">{title}</h3>
        <span className="min-w-0 flex-1 truncate text-2xs text-fg-subtle">{list.length ? note : none}</span>
        <DropdownMenu
          align="end"
          entries={entries}
          trigger={
            <Button id={`${id}-add`} size="xs" icon={Plus} disabled={disabled} aria-label={`Add to ${title}`}>
              Add
            </Button>
          }
        />
      </header>
      <Reorder.Group as="ol" axis="y" values={rows} onReorder={put} className={cn("-mx-3 flex flex-col", rows.length > 0 && "pb-1")}>
        <AnimatePresence initial={false}>
          {rows.map((r, i) => (
            <Item key={r.id} r={r} i={i} n={rows.length} sorted={sorted} disabled={disabled} spring={spring} more={more?.(r.v, i)} onRemove={() => remove(r)} onMove={(to) => move(i, to)}>
              {row(r.v, (v) => put(rows.map((x) => (x.id === r.id ? { id: x.id, v } : x))), () => remove(r))}
            </Item>
          ))}
        </AnimatePresence>
      </Reorder.Group>
    </section>
  );
}

function Item<T extends Wish>({ r, i, n, sorted, disabled, spring, more = [], onRemove, onMove, children }: { r: Row<T>; i: number; n: number; sorted?: boolean; disabled?: boolean; spring: ReturnType<typeof useSpring>; more?: MenuEntry[]; onRemove(): void; onMove(to: number): void; children: ReactNode }) {
  const drag = useDragControls();
  const text = wordsOf(r.v);
  const no = disabled ? READ_ONLY : false;
  const menu = useContextMenu((): MenuEntry[] => [
    ...(sorted
      ? ([
          { kind: "item", label: "Move up", icon: ArrowUp, disabled: no || (i ? false : "It is the first"), onSelect: () => onMove(i - 1) },
          { kind: "item", label: "Move down", icon: ArrowDown, disabled: no || (i < n - 1 ? false : "It is the last"), onSelect: () => onMove(i + 1) },
        ] satisfies MenuEntry[])
      : []),
    ...more,
    ...(sorted || more.length ? [{ kind: "separator" } as MenuEntry] : []),
    { kind: "item", label: "Remove", icon: Trash2, danger: true, disabled: no, onSelect: onRemove },
  ]);
  return (
    <Reorder.Item as="li" value={r} dragListener={false} dragControls={drag} transition={spring} initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} aria-label={text} onContextMenu={menu} className="group relative overflow-hidden bg-surface-2 last:rounded-b-md">
      <div className="mx-3 flex min-h-10 items-center gap-1 border-t border-line py-1.5">
        {sorted && <span aria-hidden className="w-4 shrink-0 text-2xs text-fg-subtle tabular">{i + 1}</span>}
        <div className="flex min-w-0 flex-1 flex-wrap items-center gap-1.5 text-fg-muted">{children}</div>
        <IconButton label="Remove" size="icon-sm" icon={Trash2} disabled={disabled} aria-label={`Remove: ${text}`} className="shrink-0 opacity-0 transition-opacity group-focus-within:opacity-100 group-hover:opacity-100 [@media(hover:none)]:opacity-100" onClick={onRemove} />
        {sorted && (
          <button
            type="button"
            disabled={disabled || n < 2}
            aria-label={`Move ${i + 1} of ${n}: ${text}. Use the arrow keys`}
            onPointerDown={(e) => drag.start(e)}
            onKeyDown={(e) => {
              if (e.key !== "ArrowUp" && e.key !== "ArrowDown") return;
              e.preventDefault();
              const to = i + (e.key === "ArrowUp" ? -1 : 1);
              if (to >= 0 && to < n) onMove(to);
            }}
            className="grid size-7 shrink-0 cursor-grab touch-none place-items-center rounded-xs text-fg-subtle outline-none hover:text-fg active:cursor-grabbing disabled:cursor-default disabled:opacity-40 k-ring"
          >
            <GripVertical size={14} />
          </button>
        )}
      </div>
    </Reorder.Item>
  );
}

// ---------------------------------------------------------------- one need

interface RowProps {
  v: Need;
  onChange(v: Need): void;
  onRemove(): void;
  known: Known;
  steps?: readonly string[];
  disabled?: boolean;
}

function NeedRow({ v, onChange, onRemove, known, steps, disabled }: RowProps) {
  const Icon = ICONS[v.type] ?? CircleCheck;
  const start = useStarts();
  // What is not chosen is not saved: `undefined` goes, and the order of the fields stays.
  const set = (p: Partial<Need>) => onChange(tidy({ ...v, ...p }) as Need);
  const free = <Token label="Counted" disabled={disabled} value={v.of === "total" ? "total" : "free"} onChange={(x) => set({ of: x === "total" ? "total" : undefined })} items={[{ value: "free", label: "free" }, { value: "total", label: "in all" }]} />;
  const head = (word = TYPES[v.type]) => (
    <span className="flex h-7 items-center gap-1.5 text-fg">
      <Icon size={14} aria-hidden className="text-fg-muted" />
      {word}
    </span>
  );
  switch (v.type) {
    case "ram":
      return (
        <>
          {head()}
          <Amount label="Memory" value={v.amount} read={readSize} onChange={(amount) => set({ amount })} disabled={disabled} />
          {free}
          <Token label="Swap" disabled={disabled} value={v.includeSwap ? "with" : "without"} onChange={(x) => set({ includeSwap: x === "with" || undefined })} items={[{ value: "without", label: "without swap" }, { value: "with", label: "with swap" }]} />
        </>
      );
    case "cpu":
      return (
        <>
          {head()}
          <Amount label="Cores" value={v.cores} read={readCount} none={v.arch ? "any cores" : undefined} start={start.cores} onChange={(cores) => set({ cores, ...(cores === undefined && { of: undefined }) })} disabled={disabled} />
          {v.cores !== undefined && <>cores {free}</>}
          <Token label="Kind of processor" disabled={disabled} value={v.arch ?? "any"} onChange={(x) => set({ arch: x === "any" ? undefined : x })} items={[...(v.cores !== undefined ? [{ value: "any", label: "any kind" }] : []), ...["amd64", "arm64", "riscv64"].map((a) => ({ value: a, label: a })), ...(v.arch && !["amd64", "arm64", "riscv64"].includes(v.arch) ? [{ value: v.arch, label: v.arch }] : [])]} />
        </>
      );
    case "gpu":
      return (
        <>
          {head("GPU")}
          <Typed label="How many" value={String(v.count ?? 1).replace(/\+$/, "")} read={(t) => (/^\s*[1-9]\d*\s*$/.test(t) ? t.trim() : undefined)} onChange={(c) => set({ count: c === "1" ? undefined : c })} disabled={disabled} />
          <Token label="In use or not" disabled={disabled} value={v.status === "any" ? "any" : "available"} onChange={(x) => set({ status: x === "any" ? "any" : undefined })} items={[{ value: "available", label: "free" }, { value: "any", label: "in use or not" }]} />
          <AutocompleteInput aria-label="Model" disabled={disabled} value={v.model ?? ""} items={known.models} maxLength={100} placeholder="any model" onChange={(m) => set({ model: m || undefined })} className="h-7 w-36 bg-surface-3 px-2 font-medium" />
          <Amount label="Memory of each" value={v.memory} read={readSize} none="any memory" start={start.memory} onChange={(memory) => set({ memory })} disabled={disabled} />
        </>
      );
    case "disk":
      return (
        <>
          {head()}
          <Amount label="Free space" value={v.free} read={readSize} none={v.kind ? "any size" : undefined} start={start.disk} onChange={(f) => set({ free: f, ...(f === undefined && { volume: undefined }) })} disabled={disabled} />
          {v.free !== undefined && "free"}
          {v.free !== undefined && (known.volumes.length > 0 || v.volume) && (
            <Token label="Where" disabled={disabled} value={v.volume ?? ""} onChange={(x) => set({ volume: x || undefined })} items={[{ value: "", label: "on the disk" }, ...[...new Set([...known.volumes, ...(v.volume ? [v.volume] : [])])].map((x) => ({ value: x, label: `in ${x}` }))]} />
          )}
          <Token label="Kind of disk" disabled={disabled} value={v.kind ?? "any"} onChange={(x) => set({ kind: x === "any" ? undefined : (x as "ssd" | "hdd") })} items={[...(v.free !== undefined ? [{ value: "any", label: "any kind" }] : []), { value: "ssd", label: "SSD" }, { value: "hdd", label: "hard disk" }]} />
        </>
      );
    case "load":
      return (
        <>
          {head("Processor")}
          less than
          <Typed label="Load" value={v.below ?? ""} read={readPercent} onChange={(below) => set({ below })} disabled={disabled} />
          busy
        </>
      );
    case "near":
      return (
        <>
          {head("Where")}
          <Token label="Service or volume" disabled={disabled} value={v.service ?? ""} onChange={(service) => set({ service })} items={[...new Set([...known.services, ...known.volumes, v.service ?? ""])].filter(Boolean).map((x) => ({ value: x, label: x }))} />
          runs
        </>
      );
    case "step":
      if (v.same)
        return (
          <>
            {head("Where the step")}
            <Token label="Step" disabled={disabled} value={v.same} onChange={(x) => set({ same: x })} items={[...new Set([...(steps ?? []), v.same])].map((x) => ({ value: x, label: x }))} />
            ran
          </>
        );
      return (
        <>
          {head()}
          <Chosen what="step" names={listOf(v.not)} all={steps ?? []} negative fixed onNames={(n) => (n.length ? set({ not: namesOf(n) }) : onRemove())} onFlip={() => {}} disabled={disabled} />
        </>
      );
    default: {
      const all = v.type === "node" ? known.nodes : v.type === "region" ? known.regions : known.labels;
      const put = (is: readonly string[], not: readonly string[]) => (is.length + not.length ? set({ is: namesOf(is), not: namesOf(not) }) : onRemove());
      const [is, not] = [listOf(v.is), listOf(v.not)];
      const both = (a: string[], b: string[]) => [...new Set([...a, ...b])];
      return (
        <>
          {head()}
          {is.length > 0 && <Chosen what={v.type} names={is} all={all} onNames={(n) => put(n, not)} onFlip={() => put([], both(not, is))} disabled={disabled} />}
          {not.length > 0 && <Chosen what={v.type} names={not} all={all} negative onNames={(n) => put(is, n)} onFlip={() => put(both(is, not), [])} disabled={disabled} />}
        </>
      );
    }
  }
}

/** What a new need begins with. A setting that is no amount counts for nothing. */
function useStarts() {
  return {
    memory: readSize(useSetting("ui.nodes.new_need_memory")) ?? "1gb",
    cores: readCount(useSetting("ui.nodes.new_need_cores")) ?? "1",
    disk: readSize(useSetting("ui.nodes.new_need_disk")) ?? "10gb",
    load: `${useSetting("ui.nodes.new_need_load")}%`,
  };
}

const chip = "h-7 rounded-sm bg-surface-3 text-[13px] font-medium text-fg shadow-[0_0_0_1px_var(--color-line)]";

/** A choice inside a sentence. */
function Token<T extends string>({ value, items, onChange, label, disabled }: { value: T; items: { value: T; label: string }[]; onChange(v: T): void; label: string; disabled?: boolean }) {
  return <Select variant="bare" aria-label={label} disabled={disabled} value={value} onChange={onChange} items={items} className={cn(chip, "max-w-full min-w-0 gap-1 pr-1.5 pl-2 text-[13px] data-disabled:opacity-80")} />;
}

/** A value inside a sentence. It counts while it is typed; what is no value counts for nothing, and goes when the field is left. */
function Typed({ value, read, onChange, label, disabled }: { value: string; read: Read; onChange(v: string): void; label: string; disabled?: boolean }) {
  const [draft, setDraft] = useState<string>();
  const text = draft ?? value;
  return (
    <input
      aria-label={label}
      aria-invalid={draft !== undefined && read(draft) === undefined ? true : undefined}
      disabled={disabled}
      value={text}
      spellCheck={false}
      autoComplete="off"
      maxLength={20}
      onFocus={(e) => e.target.select()}
      onChange={(e) => {
        setDraft(e.target.value);
        const v = read(e.target.value);
        if (v !== undefined && v !== value) onChange(v);
      }}
      onBlur={() => setDraft(undefined)}
      onKeyDown={(e: KeyboardEvent) => e.key === "Enter" && (e.preventDefault(), setDraft(undefined))}
      style={{ width: `calc(${Math.max(2, text.length)}ch + 1.1rem)` }}
      className={cn(chip, "k-no-ring px-2 text-center font-mono text-xs outline-none transition-shadow duration-[calc(140ms*var(--k-dur,1))] tabular hover:not-focus-visible:shadow-[0_0_0_1px_var(--color-line-strong)] focus-visible:shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_70%,transparent),0_0_0_3px_color-mix(in_oklab,var(--color-accent)_22%,transparent)] aria-invalid:shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-danger)_70%,transparent)] disabled:opacity-80")}
    />
  );
}

/** At least, at most, or between. none: the word for no amount at all, where that is possible. */
function Amount({ value, read, none, start = "1", onChange, label, disabled }: { value: string | number | undefined; read: Read; none?: string; start?: string; onChange(v: string | undefined): void; label: string; disabled?: boolean }) {
  const b = value === undefined ? undefined : boundsOf(value);
  const ops = [...(none ? [{ value: "any" as const, label: none }] : []), { value: "min" as const, label: "at least" }, { value: "max" as const, label: "at most" }, { value: "range" as const, label: "between" }];
  return (
    <span className="contents">
      <Token<Bound | "any"> label={`${label}: how it counts`} disabled={disabled} value={b?.op ?? "any"} onChange={(op) => onChange(op === "any" ? undefined : amountOf({ op, a: b?.a ?? start, b: b?.b || (b?.a ?? start) }))} items={ops} />
      {b && <Typed label={b.op === "range" ? `${label}, from` : label} value={b.a} read={read} onChange={(a) => onChange(amountOf({ ...b, a }))} disabled={disabled} />}
      {b?.op === "range" && (
        <>
          and
          <Typed label={`${label}, to`} value={b.b} read={read} onChange={(to) => onChange(amountOf({ ...b, b: to }))} disabled={disabled} />
        </>
      )}
    </span>
  );
}

/** Names as chips: one of them, or none of them. The last one takes the row with it. */
function Chosen({ what, names, all, negative, fixed, onNames, onFlip, disabled }: { what: string; names: readonly string[]; all: readonly string[]; negative?: boolean; fixed?: boolean; onNames(n: string[]): void; onFlip(): void; disabled?: boolean }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const rest = all.filter((x) => !names.includes(x));
  return (
    <span className="contents">
      {fixed ? "not where it ran:" : <Token label={`${what}: which`} disabled={disabled} value={negative ? "not" : "is"} onChange={(x) => x !== (negative ? "not" : "is") && onFlip()} items={[{ value: "is", label: names.length > 1 ? "is one of" : "is" }, { value: "not", label: names.length > 1 ? "is none of" : "is not" }]} />}
      <AnimatePresence initial={false} mode="popLayout">
        {names.map((x) => (
          <motion.span key={x} layout={reduce ? false : "position"} initial={{ opacity: 0, scale: reduce ? 1 : 0.8 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: reduce ? 1 : 0.8 }} transition={spring} className={cn(chip, "inline-flex max-w-full items-center pl-2", disabled && "pr-2 opacity-80")}>
            <span className="min-w-0 truncate" title={x}>{x}</span>
            {!disabled && (
              <button type="button" aria-label={`Take out ${x}`} data-chip={x} onClick={(e) => {
                const left = names.filter((y) => y !== x);
                const row = e.currentTarget.closest("li");
                passFocus(x, left, row, () => row?.querySelector<HTMLElement>('[aria-label^="Remove: "]')); // the last one takes the row along, and the list has the focus then
                onNames(left);
              }} className="grid h-7 w-6 shrink-0 place-items-center rounded-sm text-fg-subtle outline-none hover:text-fg k-ring">
                <X size={12} />
              </button>
            )}
          </motion.span>
        ))}
      </AnimatePresence>
      {!disabled && <DropdownMenu entries={rest.length ? rest.map((x) => ({ kind: "item", label: x, onSelect: () => onNames([...names, x]) })) : [{ kind: "item", label: "All are in it", disabled: "There is no other one", onSelect: () => {} }]} trigger={<Button size="icon-sm" variant="ghost" icon={Plus} aria-label={`Add a ${what}`} />} />}
    </span>
  );
}

// ---------------------------------------------------------------- options

const WORDS = {
  default: { roundrobin: "the one that waited longest", random: "any of them", fewestSteps: "the one with the fewest steps" },
  resourcesFreeType: { percentage: "by share of the node", amount: "by amount" },
  ifNone: { fail: "it fails", any: "any node will do" },
} as const;

function Options({ value, onChange, which, steps, disabled }: { value: NeedOptions; onChange(v: NeedOptions): void; which: readonly (keyof NeedOptions)[]; steps: boolean; disabled?: boolean }) {
  const has = (k: keyof NeedOptions) => which.includes(k);
  const items = <K extends keyof typeof WORDS>(k: K) => (Object.entries(WORDS[k]) as [string, string][]).filter(([x]) => steps || x !== "fewestSteps" || value.default === x).map(([v, label]) => ({ value: v, label }));
  const line = (children: ReactNode) => <p className="flex min-h-9 flex-wrap items-center gap-1.5 text-[13px] text-fg-muted">{children}</p>;
  return (
    <Disclosure label="More">
      {has("significant") &&
        line(
          <>
            Less than
            <Typed label="Difference that counts" value={value.significant ?? "10%"} read={(t) => readPercent(t) ?? (value.resourcesFreeType === "amount" ? readSize(t) : undefined)} onChange={(significant) => onChange({ ...value, significant })} disabled={disabled} />
            apart is as good
          </>,
        )}
      {has("resourcesFreeType") &&
        line(
          <>
            Compared
            <Token label="How free resources are compared" disabled={disabled} value={value.resourcesFreeType ?? "percentage"} onChange={(x) => onChange({ ...value, resourcesFreeType: x === "amount" ? "amount" : undefined, ...(x !== "amount" && value.significant && !value.significant.endsWith("%") && { significant: undefined }) })} items={items("resourcesFreeType")} />
          </>,
        )}
      {has("default") &&
        line(
          <>
            Of those as good,
            <Token label="Of those as good" disabled={disabled} value={value.default ?? "roundrobin"} onChange={(x) => onChange({ ...value, default: x === "roundrobin" ? undefined : (x as NeedOptions["default"]) })} items={items("default")} />
          </>,
        )}
      {has("ifNone") &&
        line(
          <>
            When none fits in time,
            <Token label="When none fits in time" disabled={disabled} value={value.ifNone ?? "fail"} onChange={(x) => onChange({ ...value, ifNone: x === "any" ? "any" : undefined })} items={items("ifNone")} />
          </>,
        )}
    </Disclosure>
  );
}
