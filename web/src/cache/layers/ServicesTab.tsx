// Why was my build slow? The steps of a service as a stack, the first one at
// the bottom, each with its size and what its last builds did. The step where
// the last build stopped reusing says which file changed.
import { ArrowUpRight, Eraser, Layers, Lightbulb, MoreHorizontal } from "lucide-react";
import { motion } from "motion/react";
import { useState, type MouseEvent, type PointerEvent } from "react";
import { hitTone, type HitTone } from "../logic";
import { cn } from "@/lib/cn";
import { ago, bytes, duration } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Tip, Truncated } from "@/ui/tooltip";
import { hoursText, slabWidth } from "./logic";
import { serviceLayersMenu, stepMenu, type Go } from "./menus";
import * as ops from "./ops";
import { card, Failed, kindVar, useKeepTimes } from "./parts";
import { clearServiceCache } from "../service";
import { useLayerServices, useSteps } from "./queries";
import type { LayerService, StepRow, StepsView } from "./types";

const toneText: Record<HitTone, string> = { good: "text-live", fair: "text-warning", poor: "text-crashed", none: "text-fg-subtle" };
const pct = (f: number) => `${Math.round(f * 100)}%`;
const key = (s: Pick<LayerService, "projectId" | "serviceId">) => `${s.projectId}/${s.serviceId}`;

export function ServicesTab({ service, go, narrow }: { service: string; go: Go; narrow: boolean }) {
  const q = useLayerServices();
  const good = useSetting("ui.cache.hit_rate_good");
  const list = q.data ?? [];
  // Without a choice the largest one is shown, and it stays when a build makes another one larger.
  const [first, setFirst] = useState("");
  const cur = list.find((s) => key(s) === service) ?? list.find((s) => key(s) === first) ?? list[0];
  if (cur && key(cur) !== first) setFirst(key(cur));
  if (q.isError && !q.data) return <Failed error={q.error} retry={() => q.refetch()} />;
  if (q.data && !cur)
    return (
      <div className={cn(card, "grid flex-1 place-items-center")}>
        <EmptyState icon={Layers} title="No builds yet" body="Services built from a repository are here after their first build." />
      </div>
    );
  const name = (s: LayerService) => `${s.project} / ${s.service}`;
  return (
    <div className={cn("flex min-h-0 flex-1 gap-2.5", narrow && "flex-col")}>
      {narrow ? (
        <Select aria-label="Service" className="w-full" value={cur ? key(cur) : ""} onChange={(v) => go.service(v.split("/")[0]!, v.split("/")[1]!)} items={list.map((s) => ({ value: key(s), label: name(s), hint: bytes(s.bytes) }))} />
      ) : (
        <nav aria-label="Services" className={cn(card, "flex w-[196px] shrink-0 flex-col gap-0.5 self-stretch overflow-y-auto p-1.5")}>
          {!q.data && [0, 1, 2, 3].map((i) => <Skeleton key={i} className="m-1 h-11 rounded-sm" />)}
          {list.map((s) => (
            <ServiceItem key={key(s)} s={s} on={s === cur} tone={hitTone(s.reused, s.builds, good)} go={go} />
          ))}
        </nav>
      )}
      <section className={cn(card, "min-w-0 flex-1 p-4")} aria-label={cur ? `Steps of ${name(cur)}` : "Steps"}>
        {cur ? <Steps key={key(cur)} s={cur} go={go} narrow={narrow} good={good} /> : <StepsSkeleton />}
      </section>
    </div>
  );
}

function ServiceItem({ s, on, tone, go }: { s: LayerService; on: boolean; tone: HitTone; go: Go }) {
  const spring = useSpring("snappy");
  const menu = useContextMenu(() => serviceLayersMenu(s, go));
  return (
    <button type="button" aria-current={on || undefined} onClick={() => go.service(s.projectId, s.serviceId)} onContextMenu={menu} className="relative isolate shrink-0 rounded-md px-2.5 py-2 text-left outline-none hover:bg-tint/[0.03] k-ring">
      {on && <motion.span layoutId="cache-service" transition={spring} className="absolute inset-0 -z-10 rounded-md bg-surface-3 shadow-[0_0_0_1px_var(--color-line)]" />}
      <span className="flex items-baseline gap-2">
        <span className="min-w-0 flex-1 truncate font-display text-[13px] text-fg" title={`${s.project} / ${s.service}`}>{s.project} / {s.service}</span>
      </span>
      <span className="flex justify-between text-2xs">
        <span className={toneText[tone]}>{s.builds ? `${pct(s.reused)} reused` : "no builds"}</span>
        <span className="font-mono text-fg-subtle tabular">{bytes(s.bytes)}</span>
      </span>
    </button>
  );
}

const StepsSkeleton = () => (
  <div className="flex flex-col gap-2.5">
    <Skeleton className="mb-6 h-7 w-52" />
    {[0, 1, 2, 3, 4, 5, 6].map((i) => (
      <Skeleton key={i} className="h-10 rounded-md" />
    ))}
  </div>
);

function Steps({ s, go, narrow, good }: { s: LayerService; go: Go; narrow: boolean; good: number }) {
  const builds = useSetting("ui.cache.builds_shown");
  const [arch, setArch] = useState("");
  const [env, setEnv] = useState("");
  const [col, setCol] = useState<number | null>(null);
  const q = useSteps({ projectId: s.projectId, serviceId: s.serviceId, architecture: arch || undefined, environmentId: env || undefined, builds });
  const v = q.data;
  if (q.isError && !v) return <Failed error={q.error} retry={() => q.refetch()} />;
  if (!v) return <StepsSkeleton />;
  const most = Math.max(...v.steps.map((r) => r.bytes), 0);
  const n = v.builds.length;
  const broke = v.broke;
  const hot = col !== null ? v.builds[col] : undefined;
  const open = (i: number) => {
    const b = v.builds[i];
    if (b) ops.openBuild(v.projectId, b.environmentId, v.serviceId, b.deploymentId);
  };
  const rows = v.steps.map((r, i) => ({ r, i })).reverse(); // the first step is the ground everything stands on
  return (
    <>
      <header className="mb-1 flex flex-wrap items-center gap-2">
        <h2 className="font-display text-lg text-fg">{v.project} / {v.service}</h2>
        <span className="rounded-full bg-tint/[0.07] px-2 font-mono text-2xs leading-5 text-fg-muted tabular">{bytes(v.bytes, 1)}</span>
        {!!s.ignoredBytes && (
          <Tip content="Left for the other services that use it. This one makes it again">
            <span className="text-2xs text-fg-subtle tabular">{bytes(s.ignoredBytes)} ignored</span>
          </Tip>
        )}
        <span className="flex-1" />
        {v.environments.length > 1 && <Select variant="field" aria-label="Environment" className="h-7 min-w-28" value={v.environmentId} onChange={setEnv} items={v.environments.map((e) => ({ value: e.id, label: e.name }))} />}
        {v.architectures.length > 1 && <Segmented size="sm" aria-label="Processor" value={v.architecture} onChange={setArch} items={v.architectures.map((a) => ({ value: a, label: a === "amd64" ? "x64" : a === "arm64" ? "ARM" : a }))} />}
        <Button size="sm" icon={Eraser} disabled={!v.mayDelete} title={v.mayDelete ? "Delete what only this service uses, and ignore the rest" : "You need the Deploy right on this project"} onClick={() => clearServiceCache(v.serviceId, v.service)}>
          Clear…
        </Button>
        <IconButton label="More" size="icon-sm" icon={MoreHorizontal} onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, serviceLayersMenu(s, go))} />
      </header>
      {!v.steps.length ? (
        <EmptyState icon={Layers} title="No steps yet" body="The next build of this service fills this in." />
      ) : (
        <>
          <p className="mb-3 text-xs text-fg-subtle">The first step is at the bottom. A step is only reused when everything under it is.</p>
          {/* The line that says which build the pointer is on; its height is always there. */}
          <div className={cn("mb-1 grid h-5 items-center gap-x-4 text-2xs text-fg-subtle", cols(narrow))}>
            {!narrow && <span className="text-center">Wider is larger</span>}
            {!narrow && <span className="text-right">Size</span>}
            <span className="flex min-w-0 justify-between gap-2" style={{ maxWidth: hot ? undefined : Math.max(120, n * CELL - 3) }}>
              {hot ? <span className="truncate text-fg">{ago(hot.startedAt)}, took {duration(hot.durationMs)}{hot.branch ? `, ${hot.branch}` : ""}{hot.commit ? ` ${hot.commit.slice(0, 7)}` : ""}</span> : <span>Last {n} {n === 1 ? "build" : "builds"}</span>}
              {!hot && n * CELL > 120 && <span>newest</span>}
            </span>
            <span>Keep</span>
          </div>
          <div>
            {rows.map(({ r, i }) => (
              <div key={`${i} ${r.step}`}>
                <Step v={v} r={r} width={slabWidth(r.bytes, most)} col={col} onCol={setCol} onOpen={open} narrow={narrow} readOnly={go.readOnly} />
                {broke?.row === i && <Broke v={v} />}
              </div>
            ))}
          </div>
          <div className={cn("mt-4 grid gap-2.5", narrow ? "grid-cols-2" : "grid-cols-[1fr_1fr_1.4fr]")}>
            <Stat name="Reused" value={pct(v.reused)} tone={toneText[hitTone(v.reused, n, good)]} note={`of all steps, last ${n} builds`} />
            <Stat name="Time saved" value={v.savedMs ? duration(v.savedMs) : "None yet"} note={v.savedMs && n ? `${duration(v.savedMs / n)} per build` : "Known once a step was reused"} />
            <div className={cn("rounded-md p-3 text-xs", narrow && "col-span-2", v.tip ? "bg-warning/10" : "bg-tint/[0.03]")}>
              <h3 className={cn("mb-1 flex items-center gap-1.5", v.tip ? "text-warning" : "text-fg-subtle")}><Lightbulb size={12} /> Tip</h3>
              <p className="text-pretty text-fg-muted">{v.tip || "Nothing stands out in these builds."}</p>
            </div>
          </div>
        </>
      )}
    </>
  );
}

/** A build in a row of cells: 16 px and the gap. */
const CELL = 19;

const cols = (narrow: boolean) => (narrow ? "grid-cols-[1fr_104px]" : "grid-cols-[minmax(170px,300px)_52px_minmax(120px,1fr)_104px]");

const Stat = ({ name, value, note, tone }: { name: string; value: string; note: string; tone?: string }) => (
  <div className="rounded-md bg-tint/[0.03] p-3">
    <h3 className="text-xs text-fg-subtle">{name}</h3>
    <p className={cn("font-display text-xl text-fg tabular", tone)}>{value}</p>
    <p className="text-2xs text-fg-subtle">{note}</p>
  </div>
);

function Step({ v, r, width, col, onCol, onOpen, narrow, readOnly }: { readOnly: boolean; v: StepsView; r: StepRow; width: number; col: number | null; onCol(c: number | null): void; onOpen(i: number): void; narrow: boolean }) {
  const times = useKeepTimes();
  const menu = useContextMenu(() => stepMenu(v, r, times, readOnly));
  const spring = useSpring("gentle");
  const ran = r.cells.filter((c) => c === "ran").length;
  const had = r.cells.filter((c) => c !== "-").length;
  const slab = (
    <div className="flex min-w-0 justify-center">
      <motion.div className="k-kind h-9.5 min-w-0 rounded-md px-3 shadow-pop" style={kindVar(r.kind)} initial={false} animate={{ width: `${width * 100}%`, opacity: r.ignored ? 0.45 : 1 }} transition={spring}>
        <Truncated as="div" className="text-[13px] leading-9.5 font-medium text-fg">{r.label}</Truncated>
      </motion.div>
    </div>
  );
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button
    <div className={cn("grid items-center gap-x-4", cols(narrow), narrow ? "gap-y-1.5 py-2" : "h-12")} onContextMenu={menu}>
      {slab}
      {r.ignored && <span className="sr-only">Ignored: the next build makes it again</span>}
      {!narrow && <span className="text-right font-mono text-2xs text-fg-muted tabular">{r.ignored ? <Tip content="Ignored: the next build makes it again"><span className="text-fg-subtle line-through">{bytes(r.bytes)}</span></Tip> : r.bytes ? bytes(r.bytes) : <Tip content="Its layer is not there any more, or it is empty"><span className="text-fg-subtle">0b</span></Tip>}</span>}
      <div className={cn("min-w-0", narrow && "col-span-2 row-start-2")}>
        {r.cells.length ? <Cells cells={r.cells} label={had ? `${r.label}: reused in ${had - ran} of ${had} builds` : `${r.label}: not in these builds`} col={col} onCol={onCol} onOpen={onOpen} /> : <span className="text-2xs text-fg-subtle">Stays between builds</span>}
      </div>
      <Keep v={v} r={r} times={times} readOnly={readOnly} />
    </div>
  );
}

/** One cell per build. The pointer lights up the whole build in every step; a click opens it. */
function Cells({ cells, label, col, onCol, onOpen }: { cells: string[]; label: string; col: number | null; onCol(c: number | null): void; onOpen(i: number): void }) {
  const at = (e: PointerEvent | MouseEvent) => {
    const r = e.currentTarget.getBoundingClientRect();
    return Math.max(0, Math.min(cells.length - 1, Math.floor(((e.clientX - r.left) / r.width) * cells.length)));
  };
  return (
    <div
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- one stop for a row of builds, drawn as cells, which <input type="range"> cannot be
      role="slider"
      tabIndex={0}
      aria-label={`${label}. Arrow keys choose a build, Enter opens it`}
      aria-valuemin={1}
      aria-valuemax={cells.length}
      aria-valuenow={(col ?? cells.length - 1) + 1}
      aria-valuetext={`Build ${(col ?? cells.length - 1) + 1} of ${cells.length}: ${{ reused: "reused", ran: "ran", "-": "had no such step" }[cells[col ?? cells.length - 1]!] ?? ""}`}
      onPointerMove={(e) => onCol(at(e))}
      onPointerLeave={() => onCol(null)}
      onBlur={() => onCol(null)}
      onClick={(e) => onOpen(at(e))}
      onKeyDown={(e) => {
        const i = col ?? cells.length - 1;
        const to = { ArrowLeft: i - 1, ArrowRight: i + 1, Home: 0, End: cells.length - 1 }[e.key];
        if (to !== undefined) onCol(Math.max(0, Math.min(cells.length - 1, to)));
        else if (e.key === "Enter") onOpen(i);
        else return;
        e.preventDefault();
      }}
      style={{ maxWidth: cells.length * CELL - 3 }}
      className="flex h-6 cursor-pointer gap-[3px] rounded-xs outline-none k-ring"
    >
      {cells.map((c, i) => (
        // oxlint-disable-next-line react/no-array-index-key -- a cell is its place
        <span key={i} className={cn("h-full min-w-0 flex-1 rounded-[3px] transition-[opacity,scale] duration-[calc(120ms*var(--k-dur,1))]", c === "reused" ? "bg-live/45" : c === "ran" ? "bg-[repeating-linear-gradient(-45deg,transparent_0_3px,color-mix(in_oklab,var(--color-bg)_22%,transparent)_3px_5px)] bg-warning" : "bg-tint/[0.05]", col !== null && col !== i && "opacity-45", col === i && "scale-y-115")} />
      ))}
    </div>
  );
}

function Keep({ v, r, times, readOnly }: { readOnly: boolean; v: StepsView; r: StepRow; times: number[] }) {
  const value = r.keep === "hours" ? String(r.hours) : r.keep;
  const byRules = r.defaultNever ? "Always" : r.defaultHours ? hoursText(r.defaultHours) : "While there's room";
  const list = [...new Set([...times, ...(r.keep === "hours" && r.hours ? [r.hours] : [])])].sort((a, b) => a - b);
  return (
    <Select
      aria-label={`Keep ${r.label}`}
      className="h-7 w-full min-w-0 text-xs"
      disabled={!v.mayKeep || readOnly}
      value={value}
      onChange={(x) => void ops.keepStep({ projectId: v.projectId, serviceId: v.serviceId, step: r.step, ...(x === "always" || x === "default" ? { keep: x } : { keep: "hours", hours: Number(x) }) }, r.label)}
      items={[{ value: "default", label: byRules, hint: "by the rules" }, { value: "always", label: "Always" }, ...list.map((h) => ({ value: String(h), label: hoursText(h) }))]}
    />
  );
}

function Broke({ v }: { v: StepsView }) {
  const b = v.broke!;
  const files = b.files.slice(0, 2);
  const why = {
    files: `${files.join(", ")}${b.total > files.length ? ` and ${b.total - files.length} more` : ""} changed${b.commit ? ` in ${b.commit.slice(0, 7)}` : ""}`,
    new: "This step is new",
    gone: "Nothing changed, but its layer was gone. Keep it longer, or pin it",
    unknown: "Which files changed is not known",
  }[b.why];
  const last = v.builds.at(-1);
  return (
    <div className="k-rise my-1.5 flex flex-wrap items-center gap-x-3 gap-y-1 rounded-md bg-warning/12 px-3 py-2 text-xs">
      <strong className="font-medium text-warning">The last build ran again from here.</strong>
      <span className="min-w-0 flex-1 basis-52 text-fg" title={b.files.join("\n") || undefined}>{why} (+{duration(b.extraMs)}).</span>
      {last && (
        <Button size="xs" iconRight={ArrowUpRight} onClick={() => ops.openBuild(v.projectId, last.environmentId, v.serviceId, last.deploymentId)}>
          Show the build
        </Button>
      )}
    </div>
  );
}
