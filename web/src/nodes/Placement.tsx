// "Where it runs" in a service's Resources settings (config.placement, D356):
// anywhere, a number of replicas per region, or only some nodes. Nothing at
// all while there is one machine. SchemaForm draws it for x-ui.widget
// "placement", and ReplicasFromRegions in place of the replicas field while
// the regions count: one number is never edited in two places.
//
// Research: Railway's multi-region replicas (a count per region, staged like
// any setting: docs.railway.com/reference/scaling), Fly's scale count (counts
// per region, the plan shown before it is applied: docs.fly.io/launch/scale-count),
// NN/g on input steppers (minus and plus around a number that can also be
// typed, grey at the limit, the unit and the maximum said).
import { NumberField } from "@base-ui/react/number-field";
import { Link } from "@tanstack/react-router";
import { Minus, Plus, TriangleAlert, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import type { JsonSchema } from "@/api/types";
import { Checkbox } from "@/envs/parts";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { PlacementNeeds } from "@/needs/PlacementNeeds";
import { useSpring } from "@/lib/motion";
import { SettingLink, settingNode } from "@/settings/SettingLink";
import { Button, IconButton } from "@/ui/button";
import { Disclosure } from "@/ui/disclosure";
import { FieldTitle } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import type { PlacementOptions } from "./placement-api";
import { asPlacement, clean, modeOf, nodeRows, regionRows, regionsText, regionSum, seedRegions, stepLimits, toggleNode, type Mode, type PlacementValue } from "./placement-logic";
import { usePlacementOptions } from "./placement-queries";
import { useIsAdmin } from "./queries";

const titleClass = "text-xs font-medium text-fg-muted";

/** onChange's second value: what the replicas field goes back to when the regions stop counting. */
export function PlacementField({ schema, value, replicas, max, envId, readOnly, onChange }: { schema: JsonSchema; envId?: string; value: unknown; replicas: number; max: number; readOnly?: boolean; onChange(v: PlacementValue | undefined, replicas?: number): void }) {
  const o = usePlacementOptions().data;
  const spring = useSpring("snappy");
  const v = asPlacement(value);
  const mode = modeOf(v);
  const sum = regionSum(v);
  if (!o) return null;
  if (!o.on) return mode === "anywhere" ? null : <Leftover v={v} readOnly={readOnly} onClear={() => onChange(undefined, sum)} />;

  const set = (next: PlacementValue, count?: number) => !readOnly && onChange(clean(next), count);
  const pick = (m: Mode) => {
    const rest = { spread: v.spread, required: v.required };
    if (m === "anywhere") set(rest, sum);
    else if (m === "regions") set({ ...rest, regions: seedRegions(replicas, o) });
    else set({ ...rest, nodes: o.nodes.filter((n) => n.usable).map((n) => n.id) }, sum);
  };
  const docs = schema["x-ui"]?.docs;
  return (
    <div className="flex flex-col gap-1.5 pb-3">
      <FieldTitle
        label={schema.title ?? "Where it runs"}
        hint={
          <>
            {settingNode(schema.description)} {docs && <DocsLink href={docs}>Learn more</DocsLink>}
          </>
        }
        className={titleClass}
      />
      <Segmented<Mode>
        aria-label="Where it runs"
        className="self-start"
        value={mode}
        onChange={pick}
        items={[
          { value: "anywhere", label: "Anywhere", title: "On any node that can run it, on different ones first" },
          { value: "regions", label: "By region", disabled: o.regions.length || mode === "regions" ? undefined : "No node has a region yet. Give one a region on Settings, Nodes", title: "How many replicas in each region" },
          { value: "nodes", label: "Only on these nodes", title: "On the nodes you tick, and never on another one" },
        ]}
      />
      <AnimatePresence initial={false}>
        {mode !== "anywhere" && (
          <motion.div key={mode} initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="pt-0.5">{mode === "regions" ? <Regions v={v} o={o} max={max} readOnly={readOnly} set={set} /> : <Nodes v={v} o={o} readOnly={readOnly} set={set} />}</div>
          </motion.div>
        )}
      </AnimatePresence>
      <PlacementNeeds value={v.required} onChange={(required) => set({ ...v, required })} envId={envId} disabled={readOnly} />
      {/* One replica has nothing to spread. */}
      {((sum ?? replicas) > 1 || v.spread) && (
        <Disclosure label="Advanced">
          <div className="flex min-h-7 flex-wrap items-center gap-2">
            <span className="text-fg-muted">Several replicas go</span>
            <Segmented<"default" | "spread" | "pack">
              size="sm"
              aria-label="Several replicas go"
              value={v.spread || "default"}
              onChange={(s) => set({ ...v, spread: s === "default" ? "" : s })}
              items={[
                { value: "default", label: "Default", title: `This Kild's default, now: ${o.strategy === "pack" ? "together" : "apart"}` },
                { value: "spread", label: "Apart", title: "On different nodes first: one node can fail without all of them stopping" },
                { value: "pack", label: "Together", title: "On the fullest node with room first: others stay free for big work" },
              ]}
            />
          </div>
          <p className="text-2xs text-pretty text-fg-subtle">
            The default for every service is <SettingLink k="placement.strategy" />.
          </p>
        </Disclosure>
      )}
    </div>
  );
}

const box = "flex flex-col rounded-md bg-surface-2/60 px-3 shadow-[0_0_0_1px_var(--color-line)]";
const row = "flex min-h-11 items-center gap-3 py-1.5 not-first:border-t not-first:border-line/60";

interface PartProps {
  v: PlacementValue;
  o: PlacementOptions;
  readOnly?: boolean;
  set(v: PlacementValue): void;
}

function Regions({ v, o, max, readOnly, set }: PartProps & { max: number }) {
  const spring = useSpring("snappy");
  const sum = regionSum(v) ?? 0;
  const count = (name: string, n: number) => set({ ...v, regions: { ...v.regions, [name]: n } });
  return (
    <div className={box}>
      <ul aria-label="Replicas per region">
        <AnimatePresence initial={false}>
          {regionRows(v, o).map((r) => {
            const lim = stepLimits(v, r.name, max);
            return (
              <motion.li key={r.name} layout="position" exit={{ opacity: 0, scale: 0.98 }} transition={spring} className={row}>
                <Label name={r.name} dim={!r.count} detail={r.nodes} problem={r.count || r.gone ? r.problem : undefined} fix={r.gone && <>. <OpenNodes>Give a node this region</OpenNodes>, or remove it here.</>} quiet={r.problem} />
                {r.gone && <IconButton label={`Remove ${r.name}`} icon={X} size="icon-sm" disabled={readOnly || lim.min > 0} title={lim.min > 0 ? "Choose another region first" : undefined} onClick={() => count(r.name, 0)} />}
                <Stepper label={`Replicas in ${r.name}`} value={r.count} min={lim.min} max={r.gone ? r.count : lim.max} disabled={readOnly} onChange={(n) => count(r.name, n)} />
              </motion.li>
            );
          })}
        </AnimatePresence>
      </ul>
      <div className="flex h-9 items-center justify-between border-t border-line/60 text-xs">
        <span className="text-fg-muted">Together</span>
        <span className="tabular text-fg">
          {sum} {sum === 1 ? "replica" : "replicas"} <span className="text-fg-subtle">of at most {max}</span>
        </span>
      </div>
      {!!v.nodes?.length && (
        <div className="flex min-h-9 items-center gap-2 border-t border-line/60 py-1.5 text-xs text-fg-muted">
          <span className="min-w-0 flex-1 text-pretty">
            And only on{" "}
            {nodeRows(v, o)
              .filter((n) => n.on)
              .map((n) => n.name)
              .join(", ")}
          </span>
          <Button size="xs" variant="ghost" disabled={readOnly} onClick={() => set({ ...v, nodes: undefined })}>
            Allow every node
          </Button>
        </div>
      )}
    </div>
  );
}

function Nodes({ v, o, readOnly, set }: PartProps) {
  const rows = nodeRows(v, o);
  const last = rows.filter((n) => n.on).length === 1;
  return (
    <ul aria-label="Nodes it may run on" className={box}>
      {rows.map((n) => {
        const only = n.on && last;
        return (
          <li key={n.id} className={cn(row, "relative")} title={only ? "At least one node. Choose Anywhere to allow all of them" : undefined}>
            {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- Checkbox renders the input inside */}
            <label className="flex min-w-0 flex-1 items-center gap-3 select-none">
              <Checkbox checked={n.on} disabled={readOnly || only} onChange={(on) => set(toggleNode(v, n, on))} />
              <Label name={n.name} dim={!n.on} detail={n.detail} problem={n.on ? n.problem : undefined} quiet={n.problem} fix={n.gone && ". Untick it, or give a node this name."} />
            </label>
          </li>
        );
      })}
    </ul>
  );
}

/** A name over one line about it: a problem of something chosen in the warning colour, of something not chosen quietly. */
function Label({ name, dim, detail, problem, quiet, fix }: { name: string; dim: boolean; detail: string; problem?: string; quiet?: string; fix?: ReactNode }) {
  return (
    <span className="min-w-0 flex-1">
      <span className={cn("block truncate text-[13px] leading-[18px] transition-colors duration-150", dim ? "text-fg-muted" : "text-fg")}>{name}</span>
      <span className={cn("block text-2xs leading-4 text-pretty", problem ? "text-warning" : "text-fg-subtle")}>
        {problem && <TriangleAlert size={10} aria-hidden className="mr-1 inline align-[-1px]" />}
        {problem || [detail, quiet].filter(Boolean).join(" · ")}
        {problem && fix}
      </span>
    </span>
  );
}

function OpenNodes({ children }: { children: ReactNode }) {
  const admin = useIsAdmin();
  if (!admin) return <>Ask an admin to give a node this region</>;
  return (
    <Link to="/settings/nodes" className="rounded-xs text-accent underline-offset-2 outline-none hover:underline k-ring">
      {children}
    </Link>
  );
}

const stepButton = "grid size-7 place-items-center rounded-full text-fg-muted outline-none transition-[background-color,color,scale,opacity] duration-150 ease-out hover:not-data-disabled:bg-tint/[0.08] hover:not-data-disabled:text-fg active:not-data-disabled:scale-90 data-disabled:opacity-30 k-ring";

/** Minus, a number that can also be typed, plus. Holding a button goes on; the arrow keys work in the number. */
export function Stepper({ label, value, min, max, disabled, onChange }: { label: string; value: number; min: number; max: number; disabled?: boolean; onChange(n: number): void }) {
  return (
    <NumberField.Root value={value} min={min} max={max} disabled={disabled} onValueChange={(n) => n !== null && n !== value && onChange(Math.round(n))}>
      <NumberField.Group className="flex h-8 shrink-0 items-center rounded-full bg-surface p-0.5 shadow-[0_0_0_1px_var(--color-line)]">
        <NumberField.Decrement aria-label={`Fewer: ${label}`} className={stepButton}>
          <Minus size={13} strokeWidth={2.2} aria-hidden />
        </NumberField.Decrement>
        <NumberField.Input aria-label={label} className="k-no-ring tabular w-7 rounded-xs bg-transparent text-center font-mono text-xs text-fg outline-none focus-visible:bg-tint/[0.08]" />
        <NumberField.Increment aria-label={`More: ${label}`} className={stepButton}>
          <Plus size={13} strokeWidth={2.2} aria-hidden />
        </NumberField.Increment>
      </NumberField.Group>
    </NumberField.Root>
  );
}

/** Regions or nodes from a time with more machines: they still count, so they stay visible, with the way out. */
function Leftover({ v, readOnly, onClear }: { v: PlacementValue; readOnly?: boolean; onClear(): void }) {
  return (
    <div className="flex items-center gap-3 rounded-md bg-warning/[0.07] px-3 py-2 text-xs text-pretty">
      <span className="min-w-0 flex-1 text-fg-muted">
        {regionSum(v) !== undefined ? `It asks for ${regionsText(v)}` : `It may only run on ${v.nodes!.join(", ")}`}, and there is one machine now.
      </span>
      <Button size="xs" disabled={readOnly} onClick={onClear}>
        Run it anywhere
      </Button>
    </div>
  );
}

/** Stands where the replicas field stands, as high as its slider, while the regions count. */
export function ReplicasFromRegions({ schema, placement }: { schema: JsonSchema; placement: unknown }) {
  const v = asPlacement(placement);
  return (
    <div className="flex flex-col gap-1.5">
      <FieldTitle label={schema.title ?? "Replicas"} className={titleClass} />
      <div className="flex h-5 items-center gap-3 text-xs">
        <span className="min-w-0 flex-1 truncate text-fg-subtle">From the regions below: {regionsText(v)}</span>
        <output aria-label="Replicas" className="min-w-12 text-right font-mono text-2xs text-fg-muted tabular">
          {regionSum(v)}
        </output>
      </div>
    </div>
  );
}
