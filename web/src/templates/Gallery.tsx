// The template gallery inside the Add picker's Template step: search, category
// chips, springy cards; picking one opens its form (inputs, the services it
// creates); the picker's plan card below shows the server's live preview and
// notes. Gallery search filters locally (the list is small), so it is instant.
import { AnimatePresence, motion } from "motion/react";
import { ArrowUpRight, ChevronLeft, Copy, Database, HardDrive, LayoutTemplate } from "lucide-react";
import { useContextMenu } from "@/ui/context-menu";
import { useState } from "react";
import type { Draft } from "@/canvas/add/plan";
import type { AddTypeId } from "@/canvas/add/catalog";
import { NodeIcon } from "@/canvas/NodeIcon";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Field, Input, SearchInput } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { categoryOrder, csv, filterGallery, inputDefault, serviceCount, templateIcon, validateInputs } from "./logic";
import { useTemplates } from "./queries";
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
  const shown = filterGallery(all, search, cat).sort((a, b) => (a.order ?? 0) - (b.order ?? 0) || a.title.localeCompare(b.title));
  const pick = (t: TemplateView) => set({ template: t.id, values: {}, name: "" });
  return (
    <motion.div {...pageMotion(reduce, -1)} transition={spring} className="flex flex-col gap-2.5">
      <div className="flex items-center gap-2">
        <SearchInput
          data-back=""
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
      className="group flex h-[98px] cursor-default flex-col gap-1 rounded-md bg-white/[0.025] p-2.5 text-left shadow-[0_0_0_1px_var(--color-line)] transition-[background-color,box-shadow] duration-150 ease-out hover:bg-surface-2 hover:shadow-[0_0_0_1px_var(--color-line-strong),0_6px_18px_-8px_#0008] k-ring"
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
        {(t.tags ?? []).slice(0, 3).map((tag) => (
          <span key={tag} className="rounded-full bg-white/[0.05] px-1.5 text-[10px] leading-4 text-fg-subtle">
            {tag}
          </span>
        ))}
      </span>
    </motion.button>
  );
}

function TemplateDetail({ t, draft, set }: Props & { t: TemplateView }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const errors = validateInputs(t, draft.values);
  const touched = (n: string) => draft.values[n] !== undefined;
  const setValue = (name: string, v: string) => set({ values: { ...draft.values, [name]: v } });
  const vols = t.services.filter((s) => s.kind === "volume").length;
  return (
    <motion.div {...pageMotion(reduce, 1)} transition={spring} className="flex flex-col gap-2">
      <div className="flex items-start gap-2.5">
        <Button size="xs" variant="ghost" icon={ChevronLeft} data-back="" className="-ml-1.5 mt-0.5" onClick={() => set({ template: "", values: {}, name: "" })}>
          All
        </Button>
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
      <div className="flex flex-wrap items-center gap-1.5 text-2xs text-fg-subtle" aria-label="Services it creates">
        <span>Creates</span>
        {t.services
          .filter((s) => s.kind !== "volume")
          .map((s) => (
            <span key={s.key} className="flex h-6 items-center gap-1.5 rounded-full bg-white/[0.04] pr-2 pl-1 text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
              <NodeIcon icon={s.icon} name={s.name} size={16} />
              {s.name}
              {s.kind === "database" && <Database size={10} aria-label="Database" />}
            </span>
          ))}
        {vols > 0 && (
          <span className="flex items-center gap-1">
            <HardDrive size={11} aria-hidden />
            {vols} volume{vols === 1 ? "" : "s"}
          </span>
        )}
      </div>
      {t.inputs.length > 0 && (
        <div className="mt-1 grid grid-cols-2 gap-x-3">
          {t.inputs.map((i, k) => (
            <InputField key={i.name} i={i} first={k === 0} value={draft.values[i.name] ?? inputDefault(i)} error={touched(i.name) ? errors[i.name] : undefined} onChange={(v) => setValue(i.name, v)} />
          ))}
        </div>
      )}
    </motion.div>
  );
}

/** One input: a closed short list is a segmented control, a longer or suggested list a select, else a text field. */
function InputField({ i, value, error, onChange, first }: { i: TemplateInput; value: string; error?: string; onChange(v: string): void; first: boolean }) {
  const id = `k-tpl-${i.name}`;
  const title = `${i.title || i.name}${i.required ? " *" : ""}`;
  const opts = i.options ?? [];
  const hint = i.description ?? (i.setting ? "Versions come from Settings" : undefined);
  if (opts.length && !i.setting && opts.length <= 4 && opts.every((o) => o.length <= 14))
    return (
      <Field label={title} hint={hint} error={error}>
        <Segmented size="sm" aria-label={i.title || i.name} value={value} onChange={onChange} items={opts.map((o) => ({ value: o, label: o }))} className="self-start" />
      </Field>
    );
  if (opts.length)
    return (
      <Field label={title} hint={hint} error={error}>
        <Select aria-label={i.title || i.name} value={value} items={[...new Set([...opts, value].filter(Boolean))].map((o) => ({ value: o, label: o }))} onChange={onChange} className="w-full" />
      </Field>
    );
  return (
    <Field label={title} htmlFor={id} hint={hint} error={error}>
      <Input id={id} data-back={first ? "" : undefined} mono spellCheck={false} autoComplete="off" value={value} placeholder={i.default || (i.required ? "Required" : "")} aria-invalid={!!error} onChange={(e) => onChange(e.target.value)} />
    </Field>
  );
}
