// Clean up: what can go, and what it costs. Layers stand on a time line by
// their last use; what is right of the line goes. The line is a slider (APG):
// drag it, or use the arrow keys. Kinds can have a time of their own, and the
// server says before anything happens what would go, what stays and which
// builds get slower.
import { Link } from "@tanstack/react-router";
import { ArrowLeftRight, CalendarClock, Layers, ListTree, RotateCcw, Sparkles } from "lucide-react";
import { memo, useDeferredValue, useMemo, useRef, useState, type KeyboardEvent, type MouseEvent, type PointerEvent } from "react";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { Slider } from "@/ui/slider";
import { Tip } from "@/ui/tooltip";
import { bubbleText, bubbleUnit, dailyRules, estimate, H, hoursText, KIND_COLOR, KIND_LABEL, KINDS, keptHours, nextTile, staysText, swarm, ticks, timeX, xDays, type Arrow, type Bubble } from "./logic";
import { layerMenu, NOT_OURS, type Go } from "./menus";
import * as ops from "./ops";
import { card, Dot, Failed, kindVar, useBox, useKeepTimes } from "./parts";
import { useCleanupPreview, useLayerMap, useReadOnly, useRules } from "./queries";
import type { Kind, LayerGroup, LayerMap, Selection } from "./types";

const daysText = (d: number) => (d === 0 ? "everything" : hoursText(d * 24));

export function CleanupTab({ project, go, narrow }: { project: string; go: Go; narrow: boolean }) {
  const q = useLayerMap(project);
  const m = q.data;
  // Hundreds of bubbles are drawn in pieces, so that opening the tab never holds the page up.
  const drawn = useDeferredValue(m, undefined);
  const start = useSetting("ui.cache.clean_days");
  const span = useSetting("ui.cache.timeline_days");
  const [days, setDays] = useState(() => Math.min(start, span));
  const [kinds, setKinds] = useState<Partial<Record<Kind, number>>>({});
  const [now] = useState(() => Date.now());
  const sel: Selection = { unusedHours: days * 24, ...(Object.keys(kinds).length ? { kinds: kinds as Record<string, number> } : {}), ...(project ? { projectId: project } : {}) };
  if (q.isError && !m) return <Failed error={q.error} retry={() => q.refetch()} />;
  if (m && !m.layers)
    return (
      <div className={cn(card, "grid flex-1 place-items-center")}>
        <EmptyState icon={Layers} title={m.problem ? "No layers to clean up" : "Nothing to clean up"} body={m.problem || "No build has left layers yet."} />
      </div>
    );
  return (
    <div className="flex flex-1 flex-col gap-2.5">
      <TimeLine m={drawn} days={days} span={span} kinds={kinds} now={now} onDays={setDays} go={go} narrow={narrow} />
      <div className={cn("grid gap-2.5", narrow ? "grid-cols-1" : "grid-cols-[1fr_290px]")}>
        {!narrow && <Kinds m={m} days={days} kinds={kinds} onKinds={setKinds} narrow={narrow} />}
        <Result m={m} sel={sel} days={days} kinds={kinds} now={now} project={project} />
        {narrow && <Kinds m={m} days={days} kinds={kinds} onKinds={setKinds} narrow={narrow} />}
      </div>
    </div>
  );
}

const LABELS = 92;

function TimeLine({ m, days, span, kinds, now, onDays, go, narrow }: { m: LayerMap | undefined; days: number; span: number; kinds: Partial<Record<Kind, number>>; now: number; onDays(d: number): void; go: Go; narrow: boolean }) {
  const { ref, w: full } = useBox();
  const left = narrow ? 12 : LABELS;
  const w = Math.max(0, full - left - 20);
  // The rows fill the room there is while there are few of them.
  const row = Math.max(narrow ? 76 : 68, Math.min(120, Math.floor(272 / (m?.groups.length || 4))));
  const strip = narrow ? 18 : 0; // the name stands above the bubbles where there is no room beside them
  const unit = m ? bubbleUnit(m, row - strip) : 0;
  const [drag, setDrag] = useState(false);
  const x = timeX(days * 24, span) * w;
  const track = useRef<HTMLDivElement>(null);
  // The line and its pill are held where they are taken, so that neither jumps to the pointer.
  const held = useRef(0);
  const grip = {
    onPointerDown: (e: PointerEvent) => {
      if (e.button) return;
      e.currentTarget.setPointerCapture(e.pointerId);
      held.current = e.clientX - track.current!.getBoundingClientRect().left - x;
      setDrag(true);
    },
    onPointerMove: (e: PointerEvent) => {
      if (!drag) return;
      const r = track.current!.getBoundingClientRect();
      onDays(xDays((e.clientX - held.current - r.left) / r.width, span));
    },
    onLostPointerCapture: () => setDrag(false),
  };
  const onKeyDown = (e: KeyboardEvent) => {
    const to = { ArrowRight: days + 1, ArrowUp: days + 1, ArrowLeft: days - 1, ArrowDown: days - 1, PageUp: days + 7, PageDown: days - 7, Home: 0, End: span }[e.key];
    if (to === undefined) return;
    e.preventDefault();
    onDays(Math.max(0, Math.min(span, to)));
  };
  return (
    <section className={cn(card, "relative shrink-0 overflow-hidden select-none")} aria-label="Layers by when they were last used">
      <div className="flex h-11 items-center justify-between gap-3 px-4 text-xs">
        <span className="text-fg-muted">{narrow ? "Right of the line goes" : "Drag the line. What is right of it goes."}</span>
      </div>
      <div ref={ref} className="relative">
        <div className="max-h-[min(52vh,480px)] min-h-[272px] overflow-y-auto [scrollbar-width:none]">
          {!m && [0, 1, 2, 3].map((i) => <div key={i} className="flex items-center border-t border-line px-4" style={{ height: 68 }}><Skeleton className="h-9 w-2/3 rounded-full" /></div>)}
          {m?.groups.map((g) => (
            <div key={g.id} className="relative border-t border-line" style={{ height: row }}>
              <span className={cn("absolute z-[1] truncate font-display text-fg", narrow ? "top-0.5 left-3 max-w-60 text-2xs leading-4.5" : "top-2 left-4 max-w-[84px] text-xs")} title={g.name}>{g.name}</span>
              <div className="absolute bottom-0" style={{ left, width: w, top: strip }}>
                {w > 0 && <Swarm g={g} now={now} span={span} w={w} h={row - strip} unit={unit} days={days} kinds={kinds} go={go} mine={g.id !== "other" || m.admin} />}
              </div>
            </div>
          ))}
        </div>
        <div className="relative h-8 border-t border-line font-mono text-2xs text-fg-subtle" aria-hidden>
          {ticks(span, w).map((t, i) => (
            <span key={t.label} className={cn("absolute top-2 whitespace-nowrap", t.x > 0.94 ? "-translate-x-full" : i > 0 && "-translate-x-1/2")} style={{ left: left + t.x * w }}>{t.label}</span>
          ))}
        </div>
        {/* What goes: tinted from the line to the end. Moved with transforms, so dragging repaints nothing. */}
        <div className="pointer-events-none absolute inset-y-0 z-[2] overflow-hidden" style={{ left, right: 0 }}>
          <div className="absolute inset-0 origin-left bg-danger/12" style={{ transform: `translateX(${x}px)` }} />
        </div>
        <div ref={track} className="pointer-events-none absolute inset-y-0 z-[3]" style={{ left, width: w }}>
          <div
            // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- the line through the chart is the handle (WAI-ARIA APG slider)
            role="slider"
            tabIndex={0}
            aria-label="Delete layers not used for"
            aria-valuemin={0}
            aria-valuemax={span}
            aria-valuenow={days}
            aria-valuetext={days ? `${daysText(days)} or longer` : "Everything"}
            onKeyDown={onKeyDown}
            {...grip}
            className="group pointer-events-auto absolute inset-y-0 -ml-3 w-6 cursor-ew-resize touch-none outline-none"
            style={{ transform: `translateX(${x}px)` }}
          >
            <span className="absolute inset-y-0 left-1/2 w-0.5 -translate-x-1/2 bg-danger group-focus-visible:w-1 group-focus-visible:shadow-[0_0_0_2px_var(--color-surface),0_0_0_4px_var(--color-accent)]" />
          </div>
        </div>
      </div>
      <div className="pointer-events-none absolute top-2 z-[4] h-7" style={{ left, width: w }}>
        <span className="absolute left-0 inline-block" style={{ transform: `translateX(${Math.min(Math.max(x, 48), Math.max(48, w - 40))}px)` }}>
          <span {...grip} className={cn("pointer-events-auto flex h-7 w-26 -translate-x-1/2 cursor-ew-resize touch-none items-center justify-center gap-1.5 rounded-full bg-[color-mix(in_oklab,var(--color-danger),black_18%)] text-xs font-medium whitespace-nowrap text-on-accent shadow-pop transition-[scale] duration-[calc(200ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.4,0.64,1)] tabular", drag && "scale-108")}>
            <ArrowLeftRight size={11} aria-hidden /> {daysText(days)}
          </span>
        </span>
      </div>
    </section>
  );
}

function goesAway(b: Bubble, days: number, kinds: Partial<Record<Kind, number>>) {
  const keep = keptHours(b.layer?.kind, days * 24, kinds);
  return keep >= 0 && b.hours >= keep && !b.layer?.never && !b.layer?.busy;
}

/** Where bubbles stand does not depend on the line, so a drag only draws those it passes. */
function Swarm({ g, now, span, w, h, unit, days, kinds, go, mine }: { g: LayerGroup; now: number; span: number; w: number; h: number; unit: number; days: number; kinds: Partial<Record<Kind, number>>; go: Go; mine: boolean }) {
  const bubbles = useMemo(() => swarm(g, now, span, w, h, unit), [g, now, span, w, h, unit]);
  const box = useRef<HTMLDivElement>(null);
  const [focus, setFocus] = useState("");
  const stop = bubbles.some((b) => b.key === focus) ? focus : bubbles[0]?.key;
  const onKeyDown = (e: KeyboardEvent) => {
    if (!e.key.startsWith("Arrow") || !stop || e.altKey || e.ctrlKey || e.metaKey) return;
    e.preventDefault();
    const next = nextTile(bubbles.map((b) => ({ key: b.key, x: b.x - b.r, y: b.y - b.r, w: 2 * b.r, h: 2 * b.r })), stop, e.key as Arrow);
    if (!next) return;
    setFocus(next);
    box.current?.querySelector<HTMLElement>(`[data-key="${CSS.escape(next)}"]`)?.focus();
  };
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions, jsx-a11y/prefer-tag-over-role -- arrows move between the bubbles, which are buttons
    <div ref={box} role="group" aria-label={`${g.name}, by last use. Arrow keys move between layers.`} className="absolute inset-0" onKeyDown={mine ? onKeyDown : undefined}>
      {bubbles.map((b) => (
        <BubbleDot key={b.key} b={b} group={g.id} goes={goesAway(b, days, kinds)} go={go} mine={mine} tabStop={mine && b.key === stop} />
      ))}
    </div>
  );
}

const BubbleDot = memo(function BubbleDot({ b, group, goes, go, mine, tabStop }: { b: Bubble; group: string; goes: boolean; go: Go; mine: boolean; tabStop: boolean }) {
  const times = useKeepTimes();
  const l = b.layer;
  // A click opens the menu too: on a phone there is no other way to it.
  const menu = (e: MouseEvent) => openContextMenu(e, () => (l ? layerMenu(l, go, times) : [{ kind: "item", label: "List its layers", icon: ListTree, onSelect: () => go.list(group === "shared" ? undefined : group) }]));
  const name = l?.label ?? `${b.layers} ${b.layers === 1 ? "small layer" : "small layers"}`;
  const text = `${name}, ${bytes(b.bytes)}, used ${ago(b.at)}${l?.never ? ". Kept for good" : l?.busy ? ". In use now" : ""}`;
  return (
    <Tip content={text}>
      <button
        type="button"
        data-key={b.key}
        tabIndex={tabStop ? 0 : -1}
        aria-label={`${text}${goes && mine ? ". Goes" : ""}`}
        aria-haspopup="menu"
        disabled={!mine}
        onClick={menu}
        onContextMenu={mine ? menu : undefined}
        data-goes={(goes && mine) || undefined}
        className={cn("k-dot-layer k-kind absolute grid place-items-center overflow-hidden rounded-full text-center text-2xs leading-3 font-medium text-fg k-ring", mine ? "cursor-pointer" : "opacity-40")}
        style={{ ...kindVar(l?.kind), width: 2 * b.r, height: 2 * b.r, left: b.x - b.r, top: b.y - b.r }}
      >
        <span>
          {bubbleText(l ? l.label : `+${b.layers}`, b.r).map((s) => (
            <span key={s} className="block whitespace-nowrap">{s}</span>
          ))}
        </span>
      </button>
    </Tip>
  );
});

function Kinds({ m, days, kinds, onKinds, narrow }: { m: LayerMap | undefined; days: number; kinds: Partial<Record<Kind, number>>; onKinds(k: Partial<Record<Kind, number>>): void; narrow: boolean }) {
  const times = useKeepTimes();
  const stops = [0, ...times, -1];
  const nearest = (h: number) => (h < 0 ? stops.length - 1 : stops.slice(0, -1).reduce((best, s, i) => (Math.abs(s - h) < Math.abs(stops[best]! - h) ? i : best), 0));
  return (
    <section className={cn(card, "p-4 text-[13px]")} aria-label="Keep by kind">
      <h2 className="mb-2 text-xs text-fg-subtle">Or by kind: keep for</h2>
      {KINDS.map((k) => {
        const own = kinds[k];
        const h = own ?? days * 24;
        const text = h < 0 ? "Always" : h === 0 ? "Not at all" : hoursText(h);
        return (
          <div key={k} className={cn("flex items-center gap-x-3", narrow ? "h-14 flex-wrap content-center" : "h-9")}>
            <span className={cn("flex shrink-0 items-center gap-2 text-fg", narrow ? "flex-1" : "w-36")}>
              <Dot kind={k} /> {KIND_LABEL[k]}
            </span>
            <div className={cn("min-w-0 [&_span.min-w-12]:hidden", narrow ? "order-last basis-full" : "flex-1")} style={{ "--color-accent": KIND_COLOR[k] } as React.CSSProperties}>
              <Slider aria-label={`Keep ${KIND_LABEL[k].toLowerCase()}`} min={0} max={stops.length - 1} value={nearest(h)} valueText={(i) => (stops[i]! < 0 ? "Always" : stops[i] ? hoursText(stops[i]!) : "Not at all")} onChange={(i) => onKinds({ ...kinds, [k]: stops[i]! })} />
            </div>
            <span className={cn("shrink-0 text-xs tabular", narrow ? "order-1" : "w-17", own === undefined ? "text-fg-subtle" : "text-fg")}>{text}</span>
            {!narrow && <span className="w-14 shrink-0 text-right font-mono text-2xs text-fg-subtle tabular">{m ? bytes(m.kinds.find((x) => x.kind === k)?.bytes ?? 0) : ""}</span>}
            <IconButton
              label="Follow the line"
              icon={RotateCcw}
              size="icon-sm"
              className={cn("-mr-1.5 transition-opacity", own === undefined && "pointer-events-none opacity-0")}
              tabIndex={own === undefined ? -1 : 0}
              onClick={() => onKinds(Object.fromEntries(Object.entries(kinds).filter(([x]) => x !== k)))}
            />
          </div>
        );
      })}
    </section>
  );
}

function Result({ m, sel, days, kinds, now, project }: { m: LayerMap | undefined; sel: Selection; days: number; kinds: Partial<Record<Kind, number>>; now: number; project: string }) {
  const q = useCleanupPreview(sel, !!m);
  const rules = useRules(project).data;
  const readOnly = useReadOnly();
  const p = q.fresh ? q.data : undefined;
  const guess = m ? estimate(m, days * 24, kinds, now) : undefined;
  const freed = p?.bytes ?? guess?.bytes ?? 0;
  const running = m?.cleanup?.running ? m.cleanup : undefined;
  const stays = p?.stays ?? [];
  const noDaily = readOnly
    ? NOT_OURS
    : rules && !rules.editable
      ? rules.locked
        ? `The rules are set by ${rules.locked}`
        : project
          ? "You need the right to manage this project"
          : "Only admins change the server's rules. Choose a project for its own"
      : !days && "Every day everything would leave nothing to reuse. Move the line to a day or more";
  const daily = async () => {
    if (!rules) return;
    await ops.saveRules({ ...(project ? { projectId: project } : {}), maxAgeMs: days * 24 * H, rules: dailyRules(rules.rules, kinds) });
  };
  return (
    <section className={cn(card, "flex flex-col p-4 text-xs")} aria-label="What this frees" aria-live="polite">
      <h2 className="text-fg-subtle">This frees</h2>
      <p className={cn("font-display text-3xl leading-10 text-fg tabular transition-opacity", !p && !q.isError && "opacity-70")}>{m ? bytes(freed, 1) : <Skeleton className="my-1.5 h-7 w-28" />}</p>
      {q.isError ? (
        <p className="min-h-20 text-crashed">
          Can&apos;t ask the server what would go. <button type="button" className="underline outline-none k-ring" onClick={() => q.refetch()}>Try again</button>
        </p>
      ) : (
        <div className="min-h-20 leading-5">
          <p className="text-fg-muted">{p ? `${p.layers} of ${p.total} layers, ${bytes(p.leftBytes, 1)} stay` : guess ? `About ${guess.layers} layers` : ""}</p>
          {p && ops.slowerText(p).map((s) => <p key={s} className="truncate text-warning" title={s}>{s}</p>)}
          {stays.length > 0 && (
            <Tip content={stays.map((s) => `${s.layers} (${bytes(s.bytes)}): ${ops.STAYS[s.why]}`).join(". ")}>
              <button type="button" className="cursor-help rounded-xs text-left text-fg-subtle underline decoration-dotted underline-offset-3 outline-none k-ring">{staysText(stays.reduce((n, s) => n + s.layers, 0))} though older</button>
            </Tip>
          )}
        </div>
      )}
      <span className="flex-1" />
      <div className="mt-2 flex flex-wrap gap-2">
        <Button variant="primary" icon={Sparkles} disabled={!p?.token || !!running} onClick={() => p && ops.runCleanup(p, days ? `Delete layers not used for ${daysText(days)}?` : "Delete the layers?")}>
          {running ? `Cleaning… ${running.layers ? Math.round((running.done / running.layers) * 100) : 0}%` : "Clean up now"}
        </Button>
        <Tip content={noDaily || "Makes this the rules from now on"}>
          <span>
            <Button icon={CalendarClock} disabled={!rules || !!noDaily} onClick={daily}>
              Do this every day
            </Button>
          </span>
        </Tip>
      </div>
      <p className="mt-2 min-h-4 text-2xs text-fg-subtle">
        {!readOnly && rules && rules.maxAgeMs > 0 && (
          <>
            Already kept at most {hoursText(rules.maxAgeMs / H)} by <Link from="/settings/cache" to="/settings/cache" search={{ tab: "rules", project: project || undefined }} className="underline decoration-dotted underline-offset-3 outline-none hover:text-fg k-ring">the rules</Link>
          </>
        )}
      </p>
    </section>
  );
}
