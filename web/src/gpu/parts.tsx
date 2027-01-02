// How GPUs are shown everywhere: a column per card that fills as it gets busy
// (one look says how many there are, what is free and what stands still), and a
// row per card with who has it.
//
// Research: Nomad's web UI shows no GPUs and its users ask for it
// (discuss.hashicorp.com/t/can-nomad-ui-show-device-nvidia-gpu-status/20379);
// Modal says what "busy" means, since a GPU at 100 % may do little
// (modal.com/docs/guide/gpu-metrics); Microsoft found GPUs of jobs half idle
// (microsoft.com/en-us/research/uploads/prodnew/2024/01/gpu-util-icse2024.pdf),
// so one that is not used is its own state; Carbon's status indicators (never
// colour alone: carbondesignsystem.com/patterns/status-indicator-pattern).
import { MoreHorizontal } from "lucide-react";
import { motion } from "motion/react";
import { Spark } from "@/dashboards/Breakdown";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { openService } from "@/nodes/ops";
import { sentence } from "@/nodes/logic";
import { SettingText } from "@/settings/SettingLink";
import { IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { Tip, Truncated } from "@/ui/tooltip";
import type { GpuMachine, GpuView } from "./api";
import { describeGpu, holder, lookOf, size, WORD, type Look } from "./logic";
import { gpuMenu } from "./ops";

/** What is in a column: full of colour while it works, hatched while it is kept, a cross bar where it cannot be used. */
const FILL: Record<Look, string> = {
  free: "bg-transparent",
  used: "bg-(--color-gpu)",
  idle: "bg-warning",
  reserved: "bg-[repeating-linear-gradient(135deg,var(--color-gpu)_0_1px,transparent_1px_3px)]",
  broken: "bg-crashed",
  out: "bg-transparent",
};
const TEXT: Record<Look, string> = { free: "text-live", used: "text-fg-muted", idle: "text-warning", reserved: "text-fg-muted", broken: "text-crashed", out: "text-fg-subtle" };

/** How high a column stands: one that is used is never quite empty, and full but faint while nobody knows how busy it is. */
const level = (g: GpuView, look: Look) => (look === "used" ? Math.max(12, Math.min(100, g.use?.percent ?? 100)) : look === "idle" ? 12 : look === "reserved" ? 100 : look === "broken" ? 100 : 0);

/** One card as a column. It rises from the bottom with a spring, by transform only. */
function Column({ g, className }: { g: GpuView; className?: string }) {
  const spring = useSpring("gentle");
  const reduce = useReduce();
  const look = lookOf(g);
  return (
    <span className={cn("relative block h-3.5 w-[5px] shrink-0 overflow-hidden rounded-[2px] bg-tint/[0.08]", look === "free" && "bg-transparent shadow-[inset_0_0_0_1px_var(--color-live)]", look === "out" && "opacity-50", className)}>
      <motion.span className={cn("absolute inset-0 origin-bottom transition-colors duration-[calc(240ms*var(--k-dur,1))]", FILL[look], look === "used" && g.use?.percent === undefined && "opacity-45")} initial={reduce ? false : { scaleY: 0 }} animate={{ scaleY: level(g, look) / 100 }} transition={spring} />
      {(look === "broken" || look === "out") && <span className={cn("absolute top-1/2 -right-px -left-px h-[1.5px] -rotate-45", look === "broken" ? "bg-surface" : "bg-fg-muted")} />}
    </span>
  );
}

/** All cards of a machine side by side. What they say is in words beside them, so they are hidden from screen readers. */
export function Columns({ gpus, className }: { gpus: readonly GpuView[]; className?: string }) {
  return (
    <span aria-hidden className={cn("flex items-center gap-[2px]", className)}>
      {gpus.map((g) => (
        <Column key={g.id} g={g} />
      ))}
    </span>
  );
}

const BUSY = "How much of the last moment it ran something. A program can do little and still keep it at 100 %";

/** A card: what it is, who has it, how busy and how warm it is. A click shows the service, the menu has the rest. */
export function GpuRow({ m, g, admin, history = true, where, own }: { m: GpuMachine; g: GpuView; admin: boolean; /** Draw its last hour. */ history?: boolean; /** Name its machine too. */ where?: boolean; /** In the service's own panel: whose it is goes without saying. */ own?: boolean }) {
  const look = lookOf(g);
  const u = g.use;
  const service = u?.projectId && u.environmentId && u.resourceId ? { projectId: u.projectId, environmentId: u.environmentId, resourceId: u.resourceId } : undefined;
  const entries = () => gpuMenu(m, g, admin);
  const menu = useContextMenu(entries);
  const memory = u?.memoryUsedBytes !== undefined ? `${bytes(u.memoryUsedBytes)}${g.memoryBytes ? ` of ${bytes(g.memoryBytes)}` : ""}` : "";
  const why = (look === "broken" || look === "out") && g.reason && !g.takenOut ? sentence(g.reason) : "";
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- shortcut: every entry is also in the row's "more" button
    <li onContextMenu={menu} className="flex min-h-11 items-start gap-2.5 rounded-md py-1.5 pr-1 pl-2.5 transition-colors duration-150 hover:bg-tint/[0.04]">
      <Column g={g} className="mt-[5px] h-6 w-1.5" />
      <div className="min-w-0 flex-1">
        <div className="flex min-w-0 items-baseline gap-1.5 text-[13px] leading-[18px]">
          <Truncated className="min-w-0 text-fg">{g.model}</Truncated>
          {size(g.memoryBytes) && <span className="tabular shrink-0 text-2xs text-fg-subtle">{size(g.memoryBytes)}</span>}
          {g.byName && (
            <Tip content="Only a service that asks for this model gets it">
              <span className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-[10px] leading-4 font-medium text-fg-muted">By name</span>
            </Tip>
          )}
        </div>
        <div className="flex min-w-0 items-baseline gap-1 text-2xs leading-4 text-fg-subtle">
          <span className={cn("shrink-0 font-medium", TEXT[look])}>{WORD[look]}</span>
          {u && !own && (
            <>
              <span className="shrink-0">{look === "reserved" ? "for" : "by"}</span>
              {service ? (
                <button type="button" onClick={() => openService(service)} className="min-w-0 truncate rounded-xs text-fg-muted underline-offset-2 outline-none hover:text-fg hover:underline k-ring">
                  {u.name}
                </button>
              ) : (
                <Truncated className="min-w-0">{holder(u)}</Truncated>
              )}
            </>
          )}
          {where && <span className="min-w-0 truncate">on {m.node === "server" ? "the server" : m.name}</span>}
          {memory && <span className="tabular shrink-0 whitespace-nowrap max-sm:hidden">· {memory}</span>}
        </div>
        {why && (
          <p className="text-2xs leading-4 text-pretty text-fg-muted select-text">
            <SettingText text={why} />
          </p>
        )}
      </div>
      {history && u?.history && u.history.some((v) => v > 0) && (
        <Tip content="How busy it was in the last hour">
          <span className="mt-1.5 w-16 shrink-0 max-sm:hidden">
            <Spark points={u.history.map((v, i) => [i, v])} max={100} color="var(--color-gpu)" className="mt-0 h-5" />
          </span>
        </Tip>
      )}
      {(u?.percent !== undefined || u?.temperature !== undefined) && (
        <span className="tabular flex w-9 shrink-0 flex-col items-end font-mono text-2xs leading-4">
          {u.percent !== undefined && (
            <Tip content={BUSY}>
              <span className="text-fg">{Math.round(u.percent)}%</span>
            </Tip>
          )}
          {u.temperature !== undefined && <span className={u.temperature >= 90 ? "text-warning" : "text-fg-subtle"}>{Math.round(u.temperature)}°C</span>}
        </span>
      )}
      <DropdownMenu align="end" entries={entries} trigger={<IconButton label={`More for ${describeGpu(g)}`} size="icon-sm" icon={MoreHorizontal} className="mt-0.5" />} />
    </li>
  );
}

export function GpuList({ m, admin, history }: { m: GpuMachine; admin: boolean; history?: boolean }) {
  return (
    <ul aria-label={`GPUs of ${m.name}`} className="flex flex-col">
      {m.gpus.map((g) => (
        <GpuRow key={g.id} m={m} g={g} admin={admin} history={history} />
      ))}
    </ul>
  );
}
