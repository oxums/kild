// How is it kept from now on? A tank per kind with a limit to drag, rules that
// read as sentences and count in order, and where layers are kept. Changes are
// a draft: the server says what they would delete before they are saved.
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { ArrowDown, ArrowUp, GripVertical, Plus, Trash2 } from "lucide-react";
import { AnimatePresence, motion, Reorder, useDragControls } from "motion/react";
import { useRef, useState, type KeyboardEvent, type PointerEvent, type ReactNode } from "react";
import { projectsQuery } from "@/api/queries";
import { useCacheUsage, useNodeImages } from "../queries";
import { ShareCard } from "../ShareCard";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useIsAdmin } from "@/nodes/queries";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Tip, Truncated } from "@/ui/tooltip";
import { covered, GIB, goesText, H, hoursText, KIND_LABEL, KINDS, move, rebase, ruleText, tankLimit, tankScale } from "./logic";
import * as ops from "./ops";
import { card, Dot, Failed, kindVar, useKeepSizes, useKeepTimes } from "./parts";
import { useLayerMap, useLayerServices, useReadOnly, useRules, useRulesEffect } from "./queries";
import type { Kind, LayerMap, LayerRulesView, Rule, RulesChange, RulesDraft, ShownKind, Unsaved } from "./types";

const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);
const newId = () => `r${crypto.randomUUID().slice(0, 8)}`;

/** The draft lives in the page, so that a look at another tab or project does not lose it. */
export function RulesTab({ project, narrow, unsaved, onUnsaved }: { project: string; narrow: boolean; unsaved?: Unsaved; onUnsaved(u?: Unsaved): void }) {
  const q = useRules(project);
  const admin = useIsAdmin();
  if (q.isError && !q.data) return <Failed error={q.error} retry={() => q.refetch()} />;
  if (!q.data) return <RulesSkeleton narrow={narrow} n={KINDS.length + (admin && !project ? 1 : 0)} />;
  return <Editor key={project} v={q.data} project={project} narrow={narrow} unsaved={unsaved} onUnsaved={onUnsaved} />;
}

const RulesSkeleton = ({ narrow, n }: { narrow: boolean; n: number }) => (
  <div className="flex flex-col gap-2.5">
    <div className={cn("grid gap-2.5", narrow ? "grid-cols-2" : n === 7 ? "grid-cols-7" : "grid-cols-6")}>
      {Array.from({ length: n }, (_, k) => (
        <Skeleton key={k} className="h-72 rounded-lg" />
      ))}
    </div>
    <Skeleton className="h-60 rounded-lg" />
  </div>
);

function Editor({ v, project, narrow, unsaved, onUnsaved }: { v: LayerRulesView; project: string; narrow: boolean; unsaved?: Unsaved; onUnsaved(u?: Unsaved): void }) {
  const saved: RulesDraft = { rules: v.rules, limits: v.limits, maxAgeMs: v.maxAgeMs, maxBytes: v.maxBytes, imagesMaxBytes: v.imagesMaxBytes };
  const d = unsaved ? rebase(unsaved.from, unsaved.to, saved) : saved;
  const m = useLayerMap(project).data;
  // Pulled images belong to no project, and only admins may list them. Each machine keeps to the limit; the tank shows the server's.
  const own = !!useIsAdmin() && !project;
  const images = useNodeImages("", own).data;
  const dirty = !same(d, saved);
  const edit = (p: Partial<RulesDraft>) => {
    const to = { ...d, ...p };
    onUnsaved(same(to, saved) ? undefined : { from: saved, to });
  };
  const age = useSetting("ui.cache.new_rule_age") / H;
  const previewAge = useSetting("ui.cache.new_rule_preview_age") / H;
  const size = useSetting("ui.cache.new_rule_size") * GIB;
  // Only what is different is sent: a value from a file stays where it is set.
  const change: RulesChange = { ...(project ? { projectId: project } : {}), ...Object.fromEntries((Object.keys(d) as (keyof RulesDraft)[]).filter((k) => !same(d[k], saved[k])).map((k) => [k, d[k]])) };
  const names = useNames();
  const readOnly = useReadOnly();
  const server = useRules("").data;
  return (
    <div className="flex flex-col gap-2.5">
      {readOnly && <p className={cn(card, "px-4 py-2.5 text-xs text-fg-muted")}>These rules do nothing now: this BuildKit is not Kild&apos;s (buildkitAddress), and its own rules decide.</p>}
      {!v.editable && (
        <p className={cn(card, "px-4 py-2.5 text-xs text-fg-muted")}>
          {v.locked ? `These rules are set by ${v.locked}. Change them there.` : project ? "You can look at these rules. To change them you need the right to manage the project." : "You can look at these rules. Only admins of this server change them; a project can have its own."}
        </p>
      )}
      <div className={cn("grid gap-2.5", narrow ? "grid-cols-2" : own ? "grid-cols-7" : "grid-cols-6")}>
        {KINDS.map((k) => (
          <Tank key={k} kind={k} used={m?.kinds.find((x) => x.kind === k)?.bytes ?? 0} ready={!!m} limit={d.limits[k] ?? 0} was={saved.limits[k] ?? 0} editable={v.editable} onLimit={(n) => edit({ limits: n ? { ...d.limits, [k]: n } : Object.fromEntries(Object.entries(d.limits).filter(([x]) => x !== k)) })} />
        ))}
        {own && <Tank kind="image" used={images?.totalBytes ?? 0} held={images?.inUseBytes} ready={!!images} limit={d.imagesMaxBytes} was={saved.imagesMaxBytes} editable={v.editable} onLimit={(n) => edit({ imagesMaxBytes: n })} />}
      </div>
      <div className={cn("grid gap-2.5", narrow ? "grid-cols-1" : "grid-cols-[1fr_290px]")}>
        <section className={cn(card, "p-4 text-[13px]")} aria-label="Rules">
          <header className="mb-1 flex h-8 items-center gap-2.5">
            <h2 className="font-display text-[15px] text-fg">Rules</h2>
            <span className="text-xs text-fg-subtle">the first that fits counts</span>
            <span className="flex-1" />
            <DropdownMenu
              align="end"
              trigger={
                <Button size="sm" icon={Plus} disabled={!v.editable}>
                  Rule
                </Button>
              }
              entries={[
                { kind: "item", label: "Keep for a time", onSelect: () => edit({ rules: [...d.rules, { id: newId(), kind: "deps", hours: age }] }) },
                { kind: "item", label: "Never delete", onSelect: () => edit({ rules: [{ id: newId(), kind: "folder", never: true }, ...d.rules] }) },
                { kind: "item", label: "Preview branches", onSelect: () => edit({ rules: [...d.rules, { id: newId(), previews: true, hours: previewAge }] }) },
                { kind: "item", label: "Up to a size", onSelect: () => edit({ rules: [...d.rules, { id: newId(), kind: "deps", maxBytes: size, perProject: !project }] }) },
              ]}
            />
          </header>
          <Reorder.Group as="ol" axis="y" values={d.rules} onReorder={(rules) => edit({ rules })} className="flex flex-col">
            <AnimatePresence initial={false}>
              {d.rules.map((r, i) => (
                <RuleRow key={r.id} r={r} i={i} n={d.rules.length} project={project} names={names} hidden={covered(d.rules, i)} age={age} editable={v.editable} onChange={(x) => edit({ rules: d.rules.map((o) => (o.id === r.id ? x : o)) })} onMove={(to) => edit({ rules: move(d.rules, i, to) })} onDelete={() => (edit({ rules: d.rules.filter((o) => o.id !== r.id) }), ops.keepFocus())} />
              ))}
            </AnimatePresence>
          </Reorder.Group>
          {project && server && server.rules.length > 0 && (
            <div className="border-t border-line py-2.5 text-xs text-fg-subtle">
              <p className="mb-1">Then the server&apos;s:</p>
              {server.rules.map((r) => (
                <p key={r.id} className="leading-5">{ruleText(r, names.name)}</p>
              ))}
            </div>
          )}
          <LastRules d={d} v={v} project={project} onChange={edit} />
        </section>
        <Side m={m} v={v} change={change} dirty={dirty} project={project} onSaved={() => onUnsaved()} onDiscard={() => (onUnsaved(), ops.keepFocus())} />
      </div>
      <ShareCard project={project} editable={v.editable} className={card} />
    </div>
  );
}

/** Names of projects and services by id, and the choices for "of …". */
function useNames() {
  const ps = useQuery(projectsQuery).data?.projects;
  const ss = useLayerServices().data;
  const projects = ps ?? [];
  const services = ss ?? [];
  const name = (projectId: string, serviceId?: string) => (serviceId ? (services.find((s) => s.serviceId === serviceId)?.service ?? (ss ? "a service without layers" : "…")) : (projects.find((p) => p.id === projectId)?.name ?? (ps ? "a deleted project" : "…")));
  return { projects, services, name };
}

// ---------------------------------------------------------------- tanks

/** held: what is in use, and stays whatever the limit. */
function Tank({ kind, used, held = 0, limit, was, ready, editable, onLimit }: { kind: ShownKind; used: number; held?: number; limit: number; was: number; ready: boolean; editable: boolean; onLimit(n: number): void }) {
  const spring = useSpring("bouncy");
  const sizes = useKeepSizes();
  const box = useRef<HTMLDivElement>(null);
  const [drag, setDrag] = useState(false);
  // The scale belongs to what is saved, so it holds still under the pointer.
  const scale = tankScale(used, was);
  const at = limit ? Math.min(1, limit / scale) : 1;
  const over = limit > 0 && used > limit;
  const note = !limit ? "No limit" : held > limit ? `${bytes(held)} is in use and stays` : over ? `${bytes(used - limit)} too much` : used > limit * 0.9 ? "Almost full" : `Room for ${bytes(limit - used)}`;
  const set = (e: PointerEvent) => {
    const r = box.current!.getBoundingClientRect();
    onLimit(tankLimit((r.bottom - e.clientY) / r.height, scale));
  };
  const onKeyDown = (e: KeyboardEvent) => {
    const step = scale >= 20 * GIB ? GIB : GIB / 2;
    const now = limit || scale;
    const by = { ArrowUp: step, ArrowRight: step, ArrowDown: -step, ArrowLeft: -step, PageUp: 5 * step, PageDown: -5 * step }[e.key];
    if (by === undefined && e.key !== "Home" && e.key !== "End") return;
    e.preventDefault();
    if (e.key === "End") return onLimit(0);
    const next = e.key === "Home" ? step : now + by!;
    onLimit(next >= scale ? 0 : Math.max(step, next));
  };
  const menu = useContextMenu((): MenuEntry[] => [
    ...sizes.map((n): MenuEntry => ({ kind: "item", label: `Up to ${bytes(n)}`, checked: limit === n, disabled: editable ? false : "You may not change these rules", onSelect: () => onLimit(n) })),
    { kind: "separator" },
    { kind: "item", label: "No limit", checked: !limit, disabled: editable ? false : "You may not change these rules", onSelect: () => onLimit(0) },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut for the slider in it
    <section className={cn(card, "min-w-0 p-3.5")} aria-label={KIND_LABEL[kind]} onContextMenu={menu}>
      <h2 className="flex items-center gap-1.5 truncate text-xs text-fg-muted"><Dot kind={kind} /> {KIND_LABEL[kind]}</h2>
      <p className="mb-2.5 flex h-8 items-center font-display text-xl leading-8 text-fg tabular">{ready ? bytes(used, 1) : <Skeleton className="h-6 w-16" />}</p>
      <div ref={box} className="relative h-44 rounded-md bg-canvas shadow-[inset_0_2px_8px_color-mix(in_oklab,var(--color-shadow)_30%,transparent),0_0_0_1px_var(--color-line)]">
        <div className="absolute inset-0 overflow-hidden rounded-md" style={kindVar(kind)}>
          <motion.div className="absolute inset-0 origin-bottom bg-[linear-gradient(to_top,color-mix(in_oklab,var(--kc)_38%,var(--color-surface)),color-mix(in_oklab,var(--kc)_72%,var(--color-surface)))]" initial={{ scaleY: 0 }} animate={{ scaleY: ready ? Math.min(1, used / scale) : 0 }} transition={spring} />
        </div>
        <div
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- the limit is dragged in the tank itself (WAI-ARIA APG slider)
          role="slider"
          tabIndex={editable ? 0 : -1}
          aria-disabled={!editable || undefined}
          aria-orientation="vertical"
          aria-label={`Limit for ${KIND_LABEL[kind].toLowerCase()}`}
          aria-valuemin={0}
          aria-valuemax={Math.round(scale / GIB)}
          aria-valuenow={limit ? +(limit / GIB).toFixed(1) : Math.round(scale / GIB)}
          aria-valuetext={limit ? `${bytes(limit)}. ${note}` : "No limit"}
          onKeyDown={editable ? onKeyDown : undefined}
          onPointerDown={(e) => {
            if (!editable || e.button) return;
            e.currentTarget.setPointerCapture(e.pointerId);
            setDrag(true);
          }}
          onPointerMove={(e) => drag && set(e)}
          onLostPointerCapture={() => setDrag(false)}
          className={cn("absolute inset-x-0 -mb-3.5 flex h-7 touch-none items-center rounded-full outline-none k-ring", editable && "cursor-ns-resize")}
          style={{ bottom: `${at * 100}%` }}
        >
          <span className={cn("absolute inset-x-0 border-t-2 border-dashed", over ? "border-warning" : "border-fg/70")} />
          <span className={cn("absolute right-1.5 rounded-full bg-fg px-2 font-mono text-2xs leading-5 font-medium text-bg shadow-pop transition-[scale] duration-[calc(200ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.4,0.64,1)] tabular", drag && "scale-110")}>{limit ? bytes(limit) : "∞"}</span>
        </div>
      </div>
      <p className={cn("mt-3.5 min-h-4 truncate text-2xs", over || (limit && used > limit * 0.9) ? "text-warning" : "text-fg-subtle")}>{ready ? note : " "}</p>
    </section>
  );
}

// ---------------------------------------------------------------- sentences

/** A choice inside a sentence. */
function Token<T extends string>({ value, items, onChange, label, disabled }: { value: T; items: { value: T; label: string; icon?: ReactNode }[]; onChange(v: T): void; label: string; disabled?: boolean }) {
  return <Select variant="bare" aria-label={label} disabled={disabled} value={value} onChange={onChange} items={items} className="h-7 min-w-0 gap-1 rounded-sm bg-surface-3 pr-1.5 pl-2 text-[13px] font-medium shadow-[0_0_0_1px_var(--color-line)] data-disabled:opacity-80" />;
}

const kindItems = [{ value: "any", label: "every layer" }, ...KINDS.map((k) => ({ value: k as string, label: KIND_LABEL[k].toLowerCase(), icon: <Dot kind={k} /> }))];

const timeItems = (times: number[], own?: number) => [...[...new Set([...times, ...(own ? [own] : [])])].sort((a, b) => a - b).map((h) => ({ value: String(h), label: hoursText(h) })), { value: "0", label: "as long as there's room" }];
const sizeItems = (sizes: number[], own?: number) => [{ value: "0", label: "any size" }, ...[...new Set([...sizes, ...(own ? [own] : [])])].sort((a, b) => a - b).map((n) => ({ value: String(n), label: bytes(n) }))];

function RuleRow({ r, i, n, project, names, hidden, age, editable, onChange, onMove, onDelete }: { r: Rule; i: number; n: number; project: string; names: ReturnType<typeof useNames>; hidden: boolean; age: number; editable: boolean; onChange(r: Rule): void; onMove(to: number): void; onDelete(): void }) {
  const drag = useDragControls();
  const spring = useSpring("snappy");
  const times = useKeepTimes();
  const sizes = useKeepSizes();
  const text = ruleText(r, names.name);
  const who = r.service ? `s:${r.service}` : r.project && !project ? `p:${r.project}` : r.previews ? "previews" : "all";
  const own = names.services.filter((s) => s.projectId === project);
  const items = [
    { value: "all", label: project ? "every service" : "every project" },
    { value: "previews", label: "preview branches" },
    ...(project ? own.map((s) => ({ value: `s:${s.serviceId}`, label: s.service })) : names.projects.map((p) => ({ value: `p:${p.id}`, label: p.name }))),
  ];
  if (!items.some((x) => x.value === who)) items.push({ value: who, label: names.name(r.project ?? "", r.service) });
  const setWho = (w: string) => onChange({ ...r, project: w.startsWith("p:") ? w.slice(2) : undefined, service: w.startsWith("s:") ? w.slice(2) : undefined, previews: w === "previews" || undefined });
  // A rule has to say how long or how much; the last of the two cannot be taken away.
  const setLimit = (p: Partial<Rule>) => {
    const next = { ...r, ...p };
    onChange(next.hours || next.maxBytes ? next : { ...next, hours: age });
  };
  const menu = useContextMenu((): MenuEntry[] => {
    const no = editable ? false : "You may not change these rules";
    return [
      { kind: "item", label: "Move up", icon: ArrowUp, disabled: no || (i ? false : "It is the first"), onSelect: () => onMove(i - 1) },
      { kind: "item", label: "Move down", icon: ArrowDown, disabled: no || (i < n - 1 ? false : "It is the last"), onSelect: () => onMove(i + 1) },
      { kind: "separator" },
      { kind: "item", label: "Delete rule", icon: Trash2, danger: true, disabled: no, onSelect: onDelete },
    ];
  });
  const dis = !editable;
  return (
    <Reorder.Item as="li" value={r} dragListener={false} dragControls={drag} transition={spring} initial={{ opacity: 0, y: -6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, scale: 0.98 }} className="group relative flex min-h-11 items-center gap-1 border-t border-line bg-surface py-1.5 first:border-t-0" aria-label={text} onContextMenu={menu}>
      <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-1.5 gap-y-1 text-fg-muted">
        <Token label="What the rule does" disabled={dis} value={r.never ? "never" : "keep"} onChange={(x) => onChange(x === "never" ? { ...r, never: true, hours: undefined, maxBytes: undefined, perProject: undefined } : { ...r, never: undefined, hours: r.hours ?? age })} items={[{ value: "keep", label: "Keep" }, { value: "never", label: "Never delete" }]} />
        {r.step ? <Truncated className="max-w-56 rounded-sm bg-tint/[0.05] px-2 font-mono text-xs leading-7 text-fg">{r.step}</Truncated> : <Token label="Kind of layer" disabled={dis} value={r.kind ?? "any"} onChange={(k) => onChange({ ...r, kind: k === "any" ? undefined : (k as Kind) })} items={kindItems} />}
        of
        {r.step ? <span className="font-medium text-fg">{names.name(r.project ?? "", r.service)}</span> : <Token label="Whose" disabled={dis} value={who} onChange={setWho} items={items} />}
        {!r.never && (
          <>
            {r.hours ? "for" : null}
            <Token label="How long" disabled={dis} value={String(r.hours ?? 0)} onChange={(h) => setLimit({ hours: Number(h) || undefined })} items={timeItems(times, r.hours)} />
            {r.hours ? "after the last use, up to" : "and up to"}
            <Token label="How much" disabled={dis} value={String(r.maxBytes ?? 0)} onChange={(b) => setLimit({ maxBytes: Number(b) || undefined, perProject: Number(b) ? r.perProject : undefined })} items={sizeItems(sizes, r.maxBytes)} />
            {!!r.maxBytes && !project && <Token label="Counted" disabled={dis} value={r.perProject ? "each" : "all"} onChange={(x) => onChange({ ...r, perProject: x === "each" || undefined })} items={[{ value: "all", label: "in all" }, { value: "each", label: "per project" }]} />}
          </>
        )}
        {hidden && (
          <Tip content="A rule above it fits everything this one does. Move it up, or delete it">
            <button type="button" className="cursor-help rounded-xs text-2xs text-warning underline decoration-dotted underline-offset-3 outline-none k-ring">Never reached</button>
          </Tip>
        )}
      </div>
      <IconButton label="Delete rule" size="icon-sm" icon={Trash2} disabled={dis} className="opacity-0 transition-opacity group-focus-within:opacity-100 group-hover:opacity-100 [@media(hover:none)]:opacity-100" onClick={onDelete} />
      <button
        type="button"
        disabled={dis}
        aria-label={`Move rule ${i + 1} of ${n}: ${text}. Use the arrow keys`}
        onPointerDown={(e) => !dis && drag.start(e)}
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
    </Reorder.Item>
  );
}

/** What comes after every rule: the settings that were there before rules. */
function LastRules({ d, v, project, onChange }: { d: RulesDraft; v: LayerRulesView; project: string; onChange(p: Partial<RulesDraft>): void }) {
  const times = useKeepTimes();
  const sizes = useKeepSizes();
  const h = Math.round(d.maxAgeMs / H);
  return (
    <div className="border-t border-line text-fg-muted">
      <div className="flex min-h-11 flex-wrap items-center gap-1.5 py-1.5">
        Everything else: keep {h ? "for" : ""}
        <Token label="How long everything else is kept" disabled={!v.editable} value={String(h)} onChange={(x) => onChange({ maxAgeMs: Number(x) * H })} items={timeItems(times, h)} />
        {h ? "after the last use" : ""}
      </div>
      {!project && (
        <div className="flex min-h-11 flex-wrap items-center gap-1.5 border-t border-line py-1.5">
          All together: up to
          <Token label="All layers together" disabled={!v.editable} value={String(d.maxBytes)} onChange={(x) => onChange({ maxBytes: Number(x) })} items={sizeItems(sizes, d.maxBytes).map((i) => (i.value === "0" ? { ...i, label: v.builderBytes ? `${bytes(v.builderBytes)}, the builder's own limit` : "the builder's own limit" } : i))} />
        </div>
      )}
    </div>
  );
}

// ---------------------------------------------------------------- what it does, and where

function Side({ m, v, change, dirty, project, onSaved, onDiscard }: { m: LayerMap | undefined; v: LayerRulesView; change: RulesChange; dirty: boolean; project: string; onSaved(): void; onDiscard(): void }) {
  const q = useRulesEffect(change, v.editable);
  const e = q.fresh ? q.data : undefined;
  const saved = useCacheUsage(project).data?.instances?.filter((i) => !i.none) ?? [];
  const goes = [e?.layers ? `${e.layers} ${e.layers === 1 ? "layer" : "layers"}` : "", e?.images ? `${e.images} ${e.images === 1 ? "image" : "images"}` : ""].filter(Boolean).join(", ");
  const seen = e?.items.slice(0, 12).map((l) => `${l.label} (${bytes(l.bytes)})`).join(", ");
  return (
    <div className="flex flex-col gap-2.5 text-xs">
      <section className={cn(card, "p-4")} aria-label="Save">
        {/* As high as its longest text, so that the buttons under it never move. */}
        <div className={cn("grid min-h-[4.25rem] content-center rounded-md p-3 text-pretty transition-colors", goes ? "bg-warning/12" : "bg-tint/[0.04]")} aria-live="polite">
          {!v.editable ? (
            <span className="text-fg-subtle">The rules run after builds{v.nextSweep ? `, and next ${goesText({ goesAt: v.nextSweep }).toLowerCase()}` : ""}.</span>
          ) : q.isError ? (
            <span className="text-crashed">{q.error instanceof Error ? q.error.message : "Can't work out what these rules do"}</span>
          ) : !e ? (
            <Skeleton className="h-4 w-40" />
          ) : goes ? (
            <span className="text-fg">
              {dirty ? "With these rules" : "By these rules"} <strong className="font-medium tabular">{bytes(e.bytes + e.imageBytes, 1)}</strong> {dirty ? "goes at once." : "goes next."}{" "}
              <Tip content={seen || (e.layers ? "Layers of projects you can't see" : "Unused ones, those pulled longest ago first")}>
                <button type="button" className="cursor-help rounded-xs text-accent underline decoration-dotted underline-offset-3 outline-none k-ring">{goes}</button>
              </Tip>
            </span>
          ) : (
            <span className="text-fg-muted">Everything there is fits these rules.</span>
          )}
        </div>
        <div className="mt-3 flex gap-2">
          <Button variant="primary" disabled={!dirty || !v.editable} onClick={async () => (await ops.saveRules(change)) && onSaved()}>
            Save rules
          </Button>
          <Button variant="ghost" disabled={!dirty} onClick={onDiscard}>
            Discard
          </Button>
        </div>
      </section>
      <section className={cn(card, "flex flex-1 flex-col p-4")} aria-label="Where it is kept">
        <h2 className="mb-2 font-display text-[15px] text-fg">Where it is kept</h2>
        {!m && <Skeleton className="h-8" />}
        {m?.caches.map((c) => (
          <Place key={c.id} name={`This server${c.name ? `, ${c.name.toLowerCase()}` : ""}`} tone={c.running ? "bg-live" : "bg-old"} note={c.outside ? "An outside BuildKit: Kild reads it, and its own rules decide" : c.running ? "BuildKit runs" : `BuildKit is stopped${c.readAt ? `, last seen ${ago(c.readAt)}` : ""}`}>
            {bytes(c.bytes)}{c.limitBytes ? ` / ${bytes(c.limitBytes)}` : ""}
          </Place>
        ))}
        {saved.map((i) => (
          <Place key={i.id} name={i.name} tone={i.error ? "bg-crashed" : "bg-accent"} note={i.error ?? `Saved caches in ${i.component}`}>
            {bytes(i.bytes)}
          </Place>
        ))}
        <Link to="/components" hash="add" className="mt-1.5 self-start rounded-xs text-fg-subtle underline decoration-dotted underline-offset-3 outline-none hover:text-fg k-ring">
          Add a registry or S3 bucket
        </Link>
      </section>
    </div>
  );
}

const Place = ({ name, note, tone, children }: { name: string; note: string; tone: string; children: ReactNode }) => (
  <Tip content={note} side="left">
    <div className="flex h-8 items-center gap-2 text-[13px] text-fg">
      <span aria-hidden className={cn("size-2 rounded-[3px]", tone)} />
      <span className="min-w-0 flex-1 truncate">{name}</span>
      <span className="font-mono text-2xs text-fg-subtle tabular">{children}</span>
    </div>
  </Tip>
);
