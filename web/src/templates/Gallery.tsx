// The template gallery inside the Add picker's Template step: search, category
// chips, springy cards; picking one opens its form (inputs, the services it
// creates); the picker's plan card below shows the server's live preview and
// notes. Gallery search filters locally (the list is small), so it is instant.
import { AnimatePresence, motion, type Transition } from "motion/react";
import { ArrowUpRight, Cable, ChevronRight, Copy, Cpu, Database, Globe, HardDrive, LayoutTemplate } from "lucide-react";
import { useContextMenu } from "@/ui/context-menu";
import { useEffect, useRef, useState, type ReactNode } from "react";
import type { Draft } from "@/canvas/add/plan";
import type { AddTypeId } from "@/canvas/add/catalog";
import { NodeIcon } from "@/canvas/NodeIcon";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Field, Input, SearchInput } from "@/ui/input";
import { FitSegmented, Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Slider } from "@/ui/slider";
import { SpinnerScan } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { PlatformWarning } from "@/images/PlatformNote";
import { cn } from "@/lib/cn";
import { holds } from "./cond";
import { categoryOrder, csv, effectiveValues, filterGallery, fullRows, inputType, inputVisible, segmentedInput, serviceCount, templateDomains, templateIcon, validateInputs, wideInput, type FetchedOptions } from "./logic";
import { useSourcedOptions, useTemplates, type SourcedState } from "./queries";
import type { TemplateInput, TemplateView } from "./types";
import { copy, errorText } from "@/panel/ops";

interface Props {
  draft: Draft;
  set(patch: Partial<Draft>): void;
  switchTo(type: AddTypeId, patch: Partial<Draft>): void;
}

const label = (c: string) => c.charAt(0).toUpperCase() + c.slice(1);

export function TemplateStep(p: Props) {
  const q = useTemplates();
  const t = q.data?.find((x) => x.id === p.draft.template);
  return (
    <AnimatePresence initial={false} mode="popLayout">
      {t ? <TemplateDetail key={`t:${t.id}`} t={t} {...p} /> : <Gallery key="gallery" {...p} />}
    </AnimatePresence>
  );
}

const pageMotion = (reduce: boolean, dir: 1 | -1) => ({
  initial: { opacity: 0, x: reduce ? 0 : 24 * dir },
  animate: { opacity: 1, x: 0 },
  exit: { opacity: 0, x: reduce ? 0 : -24 * dir, transition: { duration: 0.1 } },
});

function Gallery({ set, switchTo }: Props) {
  const q = useTemplates();
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const cols = useSetting("ui.templates.columns");
  const order = csv(useSetting("ui.templates.categories"));
  const [search, setSearch] = useState("");
  const [cat, setCat] = useState("");
  const all = q.data ?? [];
  const cats = categoryOrder(all, order);
  const shown = filterGallery(all, search, cat).sort((a, b) => Number(!!a.unavailable) - Number(!!b.unavailable) || (a.order ?? 0) - (b.order ?? 0) || a.title.localeCompare(b.title));
  const pick = (t: TemplateView) => set({ template: t.id, values: {}, name: "" });
  return (
    <motion.div {...pageMotion(reduce, -1)} transition={spring} className="flex flex-col gap-2.5">
      <div className="flex items-center gap-2">
        <SearchInput
          data-back=""
          autoFocus
          value={search}
          onChange={setSearch}
          placeholder="Search templates"
          aria-label="Search templates"
          className="flex-1"
          onKeyDown={(e) => {
            // Enter opens the first match instead of submitting the (empty) step.
            if (e.key === "Enter" && shown[0]) {
              e.preventDefault();
              e.stopPropagation();
              pick(shown[0]);
            }
          }}
        />
        <Segmented
          size="sm"
          aria-label="Category"
          value={cat || "all"}
          onChange={(v) => setCat(v === "all" ? "" : v)}
          items={[{ value: "all", label: "All" }, ...cats.map((c) => ({ value: c, label: label(c) }))]}
        />
      </div>
      {q.isPending ? (
        <div className="grid gap-2" style={{ gridTemplateColumns: `repeat(${cols}, minmax(0, 1fr))` }}>
          {Array.from({ length: cols * 3 }, (_, i) => (
            <Skeleton key={i} className="h-[98px] rounded-md" />
          ))}
        </div>
      ) : q.error ? (
        <p className="rounded-md bg-danger/10 px-3 py-2 text-xs text-pretty text-danger">{errorText(q.error)}</p>
      ) : shown.length === 0 ? (
        <div className="flex flex-col items-center gap-2 py-10 text-center text-[13px] text-fg-subtle">
          {all.length ? `No template matches “${search}”${cat ? ` in ${label(cat)}` : ""}.` : "This server offers no templates (templates.gallery.enabled is off)."}
          <Button size="sm" variant="secondary" onClick={() => switchTo("compose", { text: "", skip: [] })}>
            Paste a Compose file instead
          </Button>
        </div>
      ) : (
        <div className="grid gap-2" style={{ gridTemplateColumns: `repeat(${cols}, minmax(0, 1fr))` }}>
          {shown.map((t) => (
            <Card key={t.id} t={t} onPick={() => pick(t)} />
          ))}
        </div>
      )}
    </motion.div>
  );
}

function Card({ t, onPick }: { t: TemplateView; onPick(): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const menu = useContextMenu(() => [
    { kind: "item", label: `Use ${t.title}…`, icon: LayoutTemplate, onSelect: onPick },
    { kind: "item", label: "Open its docs", icon: ArrowUpRight, disabled: t.docs ? false : "This template links no docs", onSelect: () => window.open(t.docs, "_blank", "noopener") },
    { kind: "item", label: "Copy template id", icon: Copy, onSelect: () => void copy(t.id, "the template id") },
  ]);
  return (
    <motion.button
      type="button"
      onContextMenu={menu}
      onClick={onPick}
      whileHover={reduce ? undefined : { y: -2, scale: 1.012 }}
      whileTap={{ scale: 0.975 }}
      transition={spring}
      title={t.unavailable?.replaceAll("`", "")}
      className="group flex h-[98px] cursor-default flex-col gap-1 rounded-md bg-tint/[0.025] p-2.5 text-left shadow-[0_0_0_1px_var(--color-line)] transition-[background-color,box-shadow] duration-150 ease-out hover:bg-surface-2 hover:shadow-[0_0_0_1px_var(--color-line-strong),0_6px_18px_-8px_#0008] k-ring"
    >
      <span className="flex items-center gap-2">
        <NodeIcon icon={templateIcon(t)} name={t.title} size={22} />
        <span className="min-w-0 flex-1 truncate font-display text-[14px] text-fg">{t.title}</span>
        <span className="shrink-0 text-2xs text-fg-subtle tabular">{serviceCount(t)}</span>
      </span>
      <span className="line-clamp-2 shrink-0 text-2xs leading-4 text-fg-muted" title={t.description}>
        {t.description}
      </span>
      <span className="mt-auto flex h-4 shrink-0 gap-1 overflow-hidden">
        {t.unavailable && <CannotRunHere />}
        {(t.tags ?? []).slice(0, t.unavailable ? 1 : 3).map((tag) => (
          <span key={tag} className="rounded-full bg-tint/[0.05] px-1.5 text-[10px] leading-4 text-fg-subtle">
            {tag}
          </span>
        ))}
      </span>
    </motion.button>
  );
}

/** The mark of a template whose images have no build for the machines there are; its page says which. */
export function CannotRunHere() {
  return (
    <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-warning/15 px-1.5 text-[10px] leading-4 text-warning">
      <Cpu size={10} aria-hidden /> Cannot run here
    </span>
  );
}

function TemplateDetail({ t, draft, set }: Props & { t: TemplateView }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const base = effectiveValues(t, draft.values);
  const sourced = useSourcedOptions(t, base, (i) => inputVisible(i, base));
  const fetched: FetchedOptions = Object.fromEntries(Object.entries(sourced).map(([k, s]) => [k, s.data]));
  const eff = effectiveValues(t, draft.values, fetched);
  const errors = validateInputs(t, draft.values, fetched);
  const touched = (n: string) => draft.values[n] !== undefined;
  const setValue = (name: string, v: string) => set({ values: { ...draft.values, [name]: v } });
  const vols = t.services.filter((s) => s.kind === "volume").length;
  const shown = t.inputs.filter((i) => inputVisible(i, eff));
  const groups = [...new Set(t.inputs.map((i) => i.group ?? ""))];
  const domains = templateDomains(t, eff);
  const cols = useSetting("ui.templates.form_columns");
  // The first field takes focus as the template opens (the gallery's search it came from is gone).
  const top = useRef<HTMLDivElement>(null);
  useEffect(() => {
    top.current?.querySelector<HTMLElement>("input:not([type=hidden], [aria-hidden=true], [tabindex='-1']), [role=switch], [role=radio][tabindex='0'], [role=combobox]")?.focus({ preventScroll: true });
  }, []);
  const field = (i: TemplateInput, k: number, full: boolean) => (
    <Reveal key={i.name} reduce={reduce} spring={spring} full={full}>
      <InputField
        i={i}
        first={k === 0}
        value={eff[i.name] ?? ""}
        error={touched(i.name) ? errors[i.name] : undefined}
        source={sourced[i.name]}
        onChange={(v) => setValue(i.name, v)}
      />
    </Reveal>
  );
  return (
    <motion.div ref={top} {...pageMotion(reduce, 1)} transition={spring} className="flex flex-col gap-2">
      <div className="flex items-start gap-2.5">
        <NodeIcon icon={templateIcon(t)} name={t.title} size={30} />
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2">
            <span className="font-display text-[15px] text-fg">{t.title}</span>
            {t.docs && (
              <a href={t.docs} target="_blank" rel="noreferrer" className="flex items-center gap-0.5 text-2xs text-fg-subtle hover:text-fg">
                Docs <ArrowUpRight size={11} aria-hidden />
              </a>
            )}
          </div>
          <p className="text-xs text-pretty text-fg-muted">{t.description}</p>
        </div>
      </div>
      {t.unavailable && <PlatformWarning message={t.unavailable} />}
      <motion.div layout="position" transition={spring} className="flex flex-wrap items-center gap-1.5 text-2xs text-fg-subtle" aria-label="What it creates">
        <span>Creates</span>
        <AnimatePresence initial={false} mode="popLayout">
          {t.services
            .filter((s) => s.kind !== "volume" && holds(s.when, eff))
            .map((s) => (
              <motion.span
                key={s.key}
                layout
                initial={{ opacity: 0, scale: reduce ? 1 : 0.85 }}
                animate={{ opacity: 1, scale: 1 }}
                exit={{ opacity: 0, scale: reduce ? 1 : 0.85 }}
                transition={spring}
                className="flex h-6 items-center gap-1.5 rounded-full bg-tint/[0.04] pr-2 pl-1 text-fg-muted shadow-[0_0_0_1px_var(--color-line)]"
              >
                <NodeIcon icon={s.icon} name={s.name} size={16} />
                {s.name}
                {s.kind === "database" && <Database size={10} aria-label="Database" />}
              </motion.span>
            ))}
          {domains.map((d) => (
            <motion.span
              key={`${d.service}:${d.kind}:${d.port}`}
              layout
              initial={{ opacity: 0, scale: reduce ? 1 : 0.85 }}
              animate={{ opacity: 1, scale: 1 }}
              exit={{ opacity: 0, scale: reduce ? 1 : 0.85 }}
              transition={spring}
              title={d.kind === "http" ? `${d.service} gets a generated public domain (https), routed to its port ${d.port}` : `${d.service} gets a public ${d.kind.toUpperCase()} port on the proxy host, forwarded to its port ${d.port}`}
              className="flex h-6 items-center gap-1 rounded-full bg-accent/[0.08] px-2 text-accent/90"
            >
              {d.kind === "http" ? <Globe size={11} aria-hidden /> : <Cable size={11} aria-hidden />}
              {d.kind === "http" ? `${d.service} domain` : `${d.kind.toUpperCase()} ${d.port}`}
            </motion.span>
          ))}
        </AnimatePresence>
        {vols > 0 && (
          <motion.span layout="position" transition={spring} className="flex items-center gap-1">
            <HardDrive size={11} aria-hidden />
            {vols} volume{vols === 1 ? "" : "s"}
          </motion.span>
        )}
      </motion.div>
      {groups.map((g) => {
        const own = t.inputs.filter((i) => (i.group ?? "") === g);
        const visible = own.filter((i) => shown.includes(i));
        const full = cols < 2 ? visible.map(() => true) : fullRows(visible.map(wideInput));
        // items-start: a row's two labels and controls line up even when one hint wraps longer than the other.
        const fields = (
          <div className="grid grid-cols-2 items-start gap-x-4">
            <AnimatePresence initial={false}>{visible.map((i, k) => field(i, shown.indexOf(i), !!full[k]))}</AnimatePresence>
          </div>
        );
        if (!g) return own.length ? <div key="" className="mt-2">{fields}</div> : null;
        return (
          <Group key={g} title={g} count={visible.length} error={visible.some((i) => touched(i.name) && errors[i.name])} spring={spring} reduce={reduce}>
            {fields}
          </Group>
        );
      })}
    </motion.div>
  );
}

/** A field that springs open when its `when` starts to hold and folds away when it stops, so nothing below jumps. */
function Reveal({ children, reduce, spring, full }: { children: ReactNode; reduce: boolean; spring: Transition; full: boolean }) {
  return (
    <motion.div
      layout="position"
      initial={{ opacity: 0, height: 0, filter: reduce ? "none" : "blur(2px)" }}
      animate={{ opacity: 1, height: "auto", filter: "blur(0px)" }}
      exit={{ opacity: 0, height: 0, filter: reduce ? "none" : "blur(2px)", transition: { duration: 0.14 } }}
      transition={spring}
      className={cn("min-w-0 overflow-hidden px-0.5", full && "col-span-2")}
    >
      {/* The row gap lives inside, so it folds away with the field instead of snapping shut after it. */}
      <div className="pb-2.5">{children}</div>
    </motion.div>
  );
}

/** A titled group of inputs (x-kild.inputs[].group). "Advanced" starts folded; one with an error opens itself. */
function Group({ title, count, error, children, spring, reduce }: { title: string; count: number; error: boolean; children: ReactNode; spring: Transition; reduce: boolean }) {
  const [open, setOpen] = useState(!/^advanced$/i.test(title));
  const isOpen = open || error;
  if (count === 0) return null;
  return (
    <section className="flex flex-col">
      <button
        type="button"
        aria-expanded={isOpen}
        onClick={() => setOpen(!isOpen)}
        className="group -mx-1 flex h-7 items-center gap-1.5 rounded-md px-1 text-2xs font-medium tracking-wide text-fg-subtle uppercase outline-none hover:text-fg-muted k-ring"
      >
        <motion.span animate={{ rotate: isOpen ? 90 : 0 }} transition={spring} className="flex">
          <ChevronRight size={12} aria-hidden />
        </motion.span>
        {title}
        <span className="font-normal tabular text-fg-subtle/70 normal-case">{count}</span>
        <span className="ml-1 h-px flex-1 bg-line" aria-hidden />
      </button>
      <AnimatePresence initial={false}>
        {isOpen && (
          <motion.div
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0, transition: { duration: reduce ? 0 : 0.16 } }}
            transition={spring}
            className="overflow-hidden pt-1"
          >
            {children}
          </motion.div>
        )}
      </AnimatePresence>
    </section>
  );
}

const optLabel = (i: TemplateInput, o: string, labels?: Record<string, string>) => labels?.[o] ?? i.labels?.[o] ?? o;

/**
 * One input, by type: a switch (boolean, with its link), a segmented control
 * (a short closed list) or a select (a longer, suggested or fetched list), a
 * slider or number field with its unit, a masked secret, else a text field.
 */
function InputField({ i, value, error, onChange, first, source }: { i: TemplateInput; value: string; error?: string; onChange(v: string): void; first: boolean; source?: SourcedState }) {
  const id = `k-tpl-${i.name}`;
  const name = i.title || i.name;
  const title = `${name}${i.required ? " *" : ""}`;
  const type = inputType(i);
  if (type === "boolean")
    // Apple's settings rows: the switch leads, the title (with its link) and the hint follow, all wrapping whole (HIG, "Toggles").
    return (
      <div className="flex items-start gap-2.5 pt-1">
        <Switch id={id} checked={value === "true"} onCheckedChange={(v) => onChange(String(v))} aria-label={name} />
        <Field hint={i.description} error={error} className="min-w-0 flex-1 gap-0.5">
          <span className="flex flex-wrap items-baseline gap-x-2 text-[13px] leading-[18px] text-fg">
            <label htmlFor={id} className="cursor-default">
              {title}
            </label>
            {i.link && (
              <a href={i.link} target="_blank" rel="noreferrer" className="inline-flex items-center gap-0.5 text-xs whitespace-nowrap text-accent hover:underline">
                Read it <ArrowUpRight size={10} aria-hidden />
              </a>
            )}
          </span>
        </Field>
      </div>
    );

  if (i.sources?.length) {
    const data = source?.data;
    const opts = data?.options ?? i.fallback ?? [];
    const fetching = !!source?.fetching;
    const fallback = data?.fallback || (!!source?.error && !fetching);
    const why = data?.reason ?? (source?.error ? errorText(source.error) : "");
    const state = fetching ? "f" : fallback ? "b" : "h";
    // All three lines share one grid cell and cross-fade, so the hint is as tall as its longest state and never jumps as the fetch settles.
    const line = (k: string, cls: string, body: ReactNode) => (
      <span aria-hidden={state !== k || undefined} className={cn("col-start-1 row-start-1 transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out", state === k ? "" : "translate-y-0.5 opacity-0", cls)}>
        {body}
      </span>
    );
    const hint = (
      <span className="grid">
        {line(
          "f",
          "flex items-center gap-1",
          <>
            {fetching && <SpinnerScan size={11} />} Fetching the list…
          </>,
        )}
        {line("b", "text-warning", fallback ? `Couldn't fetch the live list, showing the template's: ${why}` : "")}
        {line("h", "", i.description ?? (data?.url ? `Live from ${new URL(data.url).host}` : ""))}
      </span>
    );
    const items = [...new Set([...opts, value].filter(Boolean))].map((o) => ({ value: o, label: optLabel(i, o, data?.labels) }));
    return (
      <Field label={title} hint={hint} error={error}>
        <Select
          aria-label={name}
          value={value}
          items={items}
          placeholder={fetching ? "Fetching…" : "Pick one"}
          onChange={onChange}
          className="w-full"
          footer={fallback && why ? <p className="max-w-72 px-2 py-1.5 text-2xs text-pretty text-warning">{why}</p> : undefined}
        />
      </Field>
    );
  }

  const opts = i.options ?? [];
  const hint = i.description ?? (i.setting ? "Versions come from Settings" : undefined);
  if (segmentedInput(i))
    return (
      <Field label={title} hint={hint} error={error}>
        <FitSegmented aria-label={name} value={value} onChange={onChange} items={opts.map((o) => ({ value: o, label: optLabel(i, o) }))} />
      </Field>
    );
  if (opts.length)
    return (
      <Field label={title} hint={hint} error={error}>
        <Select aria-label={name} value={value} items={[...new Set([...opts, value].filter(Boolean))].map((o) => ({ value: o, label: optLabel(i, o) }))} onChange={onChange} className="w-full" />
      </Field>
    );
  if (type === "number") {
    const n = Number(value);
    const range = i.min !== undefined && i.max !== undefined && i.max > i.min && i.max - i.min <= 1000;
    const rangeHint = i.min !== undefined || i.max !== undefined ? `${i.min ?? "…"}–${i.max ?? "…"}${i.unit ? ` ${i.unit}` : ""}` : undefined;
    return (
      <Field label={title} htmlFor={range ? undefined : id} hint={i.description ?? rangeHint} error={error}>
        {range ? (
          <div className="flex h-8 items-center">
            <Slider value={Number.isFinite(n) ? n : i.min!} min={i.min!} max={i.max!} unit={i.unit} onChange={(v) => onChange(String(v))} aria-label={name} />
          </div>
        ) : (
          <div className="relative">
            <Input id={id} data-back={first ? "" : undefined} mono inputMode="decimal" autoComplete="off" value={value} placeholder={i.placeholder ?? i.default} aria-invalid={!!error} onChange={(e) => onChange(e.target.value)} className={i.unit ? "pr-12" : undefined} />
            {i.unit && <span className="pointer-events-none absolute inset-y-0 right-2.5 flex items-center text-2xs text-fg-subtle">{i.unit}</span>}
          </div>
        )}
      </Field>
    );
  }
  return (
    <Field label={title} htmlFor={id} hint={hint} error={error}>
      <Input
        id={id}
        data-back={first ? "" : undefined}
        mono
        spellCheck={false}
        autoComplete={type === "secret" ? "new-password" : "off"}
        type={type === "secret" ? "password" : "text"}
        value={value}
        placeholder={i.placeholder ?? (i.default || (i.required ? "Required" : ""))}
        aria-invalid={!!error}
        onChange={(e) => onChange(e.target.value)}
      />
    </Field>
  );
}
