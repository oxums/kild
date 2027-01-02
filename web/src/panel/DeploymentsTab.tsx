// Deployments tab (docs/18-ui-design.md "Deployments tab", docs/ui/canvas.png):
// one card per deployment, border in the state colour with a soft inner glow,
// a divider between active deployments and the collapsible history.
import { ArrowRight, ChevronRight, FolderUp, GalleryVerticalEnd, RotateCw, Server } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type CSSProperties } from "react";
import { actionItem } from "@/actions/registry";
import { api } from "@/api/api";
import { useDeployments } from "@/api/queries";
import { offers, useOffered } from "@/buildlists/api";
import { builds } from "@/cache/service";
import { resourceOf } from "@/canvas/ops";
import type { Deployment, Resource } from "@/api/types";
import { gpuWait, WAITS_FOR_GPU } from "@/gpu/logic";
import { cn } from "@/lib/cn";
import { ago, duration } from "@/lib/format";
import { isKept, keptDetail } from "@/lib/kept";
import { isStarting, silentReason, startingStep } from "@/lib/listen";
import { useReduce, useSpring } from "@/lib/motion";
import { pullStatusLabel } from "@/lib/pull-format";
import { isPausedAsleep, isWakingMessage, PAUSED_ASLEEP, wakeFailure, wakeLabel, wakeStep } from "@/lib/wake";
import { usePull } from "@/live/pull";
import { writeSetting } from "@/settings/screen-write";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { showSuperuser } from "@/superuser/logic";
import { SuperuserCard } from "@/superuser/SuperuserCard";
import { listenLook, stateLabel, stateTone, toneText, type StateTone } from "@/ui/status";
import { pauseMenu } from "./runtime/menus";
import { SleepBanner } from "./runtime/SleepBanner";
import { errorText } from "./ops";
import { FolderDrop } from "./FolderDrop";
import { openDeployment } from "./panel-store";
import { deployFolderTo } from "./upload";
import { SERVER } from "@/nodes/api";
import { dotsText, nodesText } from "@/nodes/placement-logic";
import { useDeploymentPlaces } from "@/nodes/placement-queries";

const ACTIVE = new Set(["active", "sleeping", "paused", "queued", "waiting", "building", "deploying", "draining"]);
const IN_PROGRESS = new Set(["queued", "waiting", "building", "deploying"]);

const toneVar: Record<StateTone, string> = {
  live: "var(--color-live)",
  building: "var(--color-building)",
  restarting: "var(--color-restarting)",
  paused: "var(--color-paused)",
  sleeping: "var(--color-warning)", // the full yellow for the border and glow; text has --color-sleeping
  waiting: "var(--color-waiting)",
  queued: "var(--color-queued)",
  crashed: "var(--color-crashed)",
  old: "var(--color-old)",
};

export function DeploymentsTab({ envId, resource }: { envId: string; resource: Resource }) {
  // Above the list in every state; keyed so revealed values never carry over to another service.
  const top = (
    <>
      <SleepBanner envId={envId} resource={resource} />
      {showSuperuser(resource) && <SuperuserCard key={resource.id} resource={resource} />}
    </>
  );
  if (resource.kind !== "service")
    return (
      <>
        {top}
        <DeploymentsList envId={envId} resource={resource} />
      </>
    );
  return (
    <FolderDrop envId={envId} resourceId={resource.id} name={resource.name}>
      {top}
      <DeploymentsList envId={envId} resource={resource} />
    </FolderDrop>
  );
}

const folderButton = (envId: string, r: Resource) =>
  r.kind === "service" && (
    <Button size="sm" icon={FolderUp} onClick={() => void deployFolderTo(envId, r.id)}>
      Deploy a folder
    </Button>
  );

function DeploymentsList({ envId, resource }: { envId: string; resource: Resource }) {
  // A service with no status was never deployed (often only staged): nothing to fetch yet.
  // The first deployment's events give it a status, which enables the query.
  const deployed = !!resource.status;
  const { data, isPending, error, refetch } = useDeployments(resource.id, deployed);
  useOffered(deployed ? envId : undefined); // for the menus of its cards
  const historyOpen = useSetting("ui.panel.history_open");
  const limit = useSetting("ui.panel.history_limit");
  const [showAll, setShowAll] = useState(false);
  const spring = useSpring("gentle");

  if (!deployed)
    return (
      <EmptyState
        icon={GalleryVerticalEnd}
        title="Not deployed yet"
        body={resource.kind === "vm" ? "Deploying your staged changes downloads its system, makes its disk and starts it. Every deployment appears here." : "It builds and runs when you deploy your staged changes. Every deployment appears here. To deploy files from your computer, pick or drop a folder."}
        action={folderButton(envId, resource)}
      />
    );
  if (isPending)
    return (
      <div className="flex flex-col gap-3">
        {[0, 1, 2].map((i) => (
          <Skeleton key={i} className="h-[62px] rounded-[14px]" />
        ))}
      </div>
    );
  if (error)
    return (
      <EmptyState
        icon={GalleryVerticalEnd}
        title="Couldn't load deployments"
        body={errorText(error)}
        action={<Button size="sm" icon={RotateCw} onClick={() => refetch()}>Try again</Button>}
      />
    );

  const list = data.toSorted((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt));
  const current = (d: Deployment) => ACTIVE.has(d.state) && !isKept(d);
  const active = list.filter(current);
  const history = list.filter((d) => !current(d));
  const shown = showAll ? history : history.slice(0, limit);

  if (!list.length)
    return (
      <EmptyState
        icon={GalleryVerticalEnd}
        title="No deployments yet"
        body="Deploy this service to build and run it. Every deployment appears here."
        action={
          <div className="flex gap-2">
            <Button
              size="sm"
              variant="primary"
              icon={RotateCw}
              onClick={() => api.redeploy(resource.id).catch(() => {})}
            >
              Deploy now
            </Button>
            {folderButton(envId, resource)}
          </div>
        }
      />
    );

  return (
    <div className="flex flex-col">
      <ul className="flex flex-col gap-3">
        <AnimatePresence initial={false}>
          {active.map((d) => (
            <Card key={d.id} d={d} envId={envId} machine={resource.kind === "vm"} />
          ))}
        </AnimatePresence>
      </ul>
      {history.length > 0 && (
        <>
          <div className="relative -mx-4 my-3.5 flex items-center">
            <span className="h-px flex-1 bg-line-strong" />
            <button
              type="button"
              aria-expanded={historyOpen}
              onClick={() => void writeSetting("ui.panel.history_open", !historyOpen)}
              className="mx-2 inline-flex h-6 items-center gap-1 rounded-full px-2 text-2xs font-medium text-fg-subtle transition-[color,background-color,scale] duration-150 ease-out hover:bg-tint/[0.05] hover:text-fg-muted active:scale-[0.96]"
            >
              <ChevronRight size={12} className={cn("transition-transform duration-200 ease-out", historyOpen && "rotate-90")} />
              History
              <span className="tabular">{history.length}</span>
            </button>
            <span className="h-px w-4 bg-line-strong" />
          </div>
          <AnimatePresence initial={false}>
            {historyOpen && (
              <motion.div
                key="history"
                initial={{ height: 0, opacity: 0 }}
                animate={{ height: "auto", opacity: 1 }}
                exit={{ height: 0, opacity: 0 }}
                transition={spring}
                className="-mx-1 overflow-hidden px-1"
              >
                <ul className="flex flex-col gap-3 pt-0.5 pb-1">
                  <AnimatePresence initial={false}>
                    {shown.map((d) => (
                      <Card key={d.id} d={d} envId={envId} machine={resource.kind === "vm"} />
                    ))}
                  </AnimatePresence>
                </ul>
                {history.length > shown.length && (
                  <Button size="sm" variant="ghost" className="mt-2 w-full" onClick={() => setShowAll(true)}>
                    Show {history.length - shown.length} more
                  </Button>
                )}
              </motion.div>
            )}
          </AnimatePresence>
        </>
      )}
    </div>
  );
}

function Card({ d, envId, machine }: { d: Deployment; envId: string; machine: boolean }) {
  const look = gpuWait(d.state, d.message) ? WAITING : listenLook(d.state, d.message);
  const tone = wakeFailure(d.state, d.message) ? "crashed" : isWakingMessage(d.state, d.message) ? "building" : (look?.tone ?? stateTone(d.state));
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const subject = { resourceId: d.resourceId, deploymentId: d.id, envId };
  // With several machines: the ones its replicas are on.
  const places = useDeploymentPlaces(envId, d.id);
  const node = nodesText(places) || (places.length ? dotsText(places).replace(/^\d+ waiting/, "waits") : d.node);
  const menu = useContextMenu(() => [
    actionItem("deployment.open", { subject }),
    actionItem("deployment.build_logs", { subject }),
    actionItem("deployment.runtime_logs", { subject }),
    ...(d.state === "failed" || d.state === "crashed" ? [actionItem("deployment.diagnose", { subject })] : []),
    { kind: "separator" },
    actionItem("deployment.redeploy", { subject }),
    ...(builds(resourceOf(envId, d.resourceId)) ? [actionItem("deployment.redeploy_fresh", { subject }), ...(offers() ? [actionItem("deployment.build_elsewhere", { subject })] : [])] : []),
    actionItem("deployment.rollback", { subject }),
    actionItem("deployment.abort", { subject }),
    ...pauseMenu(envId, d),
    { kind: "separator" },
    actionItem("deployment.copy_sha", { subject }),
    actionItem("deployment.open_commit", { subject }),
    actionItem("deployment.diff", { subject }),
  ]);
  const open = () => openDeployment(d.resourceId, d.id);
  const glowMotion = useSetting("ui.deployments.glow_motion");
  return (
    <motion.li
      layout="position"
      initial={{ opacity: 0, y: reduce ? 0 : -10, scale: reduce ? 1 : 0.97 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      exit={{ opacity: 0, scale: 0.97, transition: { duration: 0.15 } }}
      transition={spring}
      onContextMenu={menu}
      onClick={(e) => !(e.target as HTMLElement).closest("button") && open()}
      onKeyDown={(e) => e.key === "Enter" && e.target === e.currentTarget && open()}
      tabIndex={0}
      aria-label={`${d.title}, ${machine && d.state === "paused" ? "Off" : isKept(d) ? "Kept" : (look?.label ?? stateLabel(d.state))}`}
      style={{ "--tone": toneVar[tone] } as CSSProperties}
      className={cn(
        "group relative isolate flex min-h-[62px] cursor-default items-center gap-3 overflow-hidden rounded-[14px] px-4 py-2.5 outline-none",
        "border-2 border-[color-mix(in_oklab,var(--tone)_72%,transparent)] bg-[color-mix(in_oklab,var(--color-bg),var(--color-canvas)_50%)]",
        "shadow-[inset_0_1px_0_color-mix(in_oklab,var(--color-tint)_3%,transparent)]",
        "transition-[--tone,box-shadow,background-color] duration-[calc(300ms*var(--k-dur,1))] ease-out",
        "hover:bg-canvas focus-visible:ring-2 focus-visible:ring-accent/60",
        tone === "old" && "border-[color-mix(in_oklab,var(--tone)_45%,transparent)] shadow-[inset_0_1px_0_color-mix(in_oklab,var(--color-tint)_3%,transparent)]",
      )}
    >
      {/* The state colour's glow drifts like smoke along the bottom edge (ui.css .k-smoke; still with reduced motion or ui.deployments.glow_motion off). Asleep it is fainter: calm, and yellow text on it stays readable. */}
      {tone !== "old" && <span aria-hidden className={cn("k-smoke transition-opacity duration-[calc(300ms*var(--k-dur,1))]", !glowMotion && "k-smoke-still", tone === "sleeping" && "opacity-70 in-data-[theme=light]:opacity-45")} />}
      <div className="min-w-0 flex-1">
        <div className="truncate text-[14px] leading-5 text-fg">{d.title || `Deployment #${d.revision}`}</div>
        <div title={(look && d.message) || d.builtOn?.wait} className={cn("mt-0.5 truncate font-mono text-[11px] leading-4 tabular transition-colors duration-[calc(300ms*var(--k-dur,1))]", toneText[tone], tone === "old" && "text-fg-subtle")}>
          <StatusText d={d} />
        </div>
      </div>
      <div className="flex shrink-0 items-center gap-1.5">
        {d.emulated && (
          <span
            className="inline-flex h-6 items-center rounded-full bg-warning/15 px-2 font-mono text-[10px] text-warning"
            title={`Runs under emulation (QEMU) as ${d.architecture}: several times slower than the machine's own architecture.`}
          >
            emulated
          </span>
        )}
        {node && tone !== "old" && (
          <span title={places.length ? dotsText(places) : undefined} className="inline-flex h-6 max-w-44 items-center gap-1 rounded-full bg-tint/[0.05] px-2 font-mono text-[10px] text-fg-muted">
            <Server size={11} strokeWidth={1.8} aria-hidden className="shrink-0" />
            <span className="truncate">{node}</span>
          </span>
        )}
        <IconButton
          label="Open deployment"
          icon={ArrowRight}
          size="icon-sm"
          className={cn("h-6 w-9 rounded-full bg-tint/[0.05]", toneText[tone], tone === "old" && "text-fg-muted")}
          onClick={open}
        />
      </div>
    </motion.li>
  );
}

/** Held until somebody gives a GPU back (D381): what ServiceStatus shows on the canvas too. */
export const WAITING = { label: WAITS_FOR_GPU, tone: "waiting" } as const;

/** One interval per mounted card that needs it; stops when the build ends. */
function useNow(active: boolean): number {
  const tick = useSetting("ui.panel.elapsed_tick");
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    if (!active) return;
    const t = setInterval(() => setNow(Date.now()), tick);
    return () => clearInterval(t);
  }, [active, tick]);
  return now;
}

/** detail: only what the state label next to it doesn't already say (the sheet pairs it with StatusLine, and has the card of a pull further down). */
export function useStatusText(d: Deployment, detail?: boolean): string {
  const now = useNow(IN_PROGRESS.has(d.state));
  // While its image is pulled (D83), or sent from the machine that built it (D412): "(12s) Pulling 42%" instead of "Deploying...".
  const pull = usePull(d.state === "sleeping" || d.state === "building" || (d.state === "deploying" && d.step !== "predeploy") ? d.id : undefined);
  if (isWakingMessage(d.state, d.message)) return detail ? wakeStep(d.message, pull) : wakeLabel(d.message, pull);
  const pulling = d.state === "sleeping" ? undefined : pullStatusLabel(pull);
  if (pulling) return `${since(d, now)} ${pulling}`;
  if (gpuWait(d.state, d.message)) return detail ? since(d, now) : `${since(d, now)} ${WAITS_FOR_GPU}`;
  return detail ? statusDetail(d, now) : statusText(d, now);
}

const StatusText = ({ d }: { d: Deployment }) => <>{useStatusText(d)}</>;

/** How long the step it is in takes already. */
const since = (d: Deployment, now: number) => `(${duration(now - Date.parse(d.state === "building" ? (d.buildStartedAt ?? d.createdAt) : (d.buildFinishedAt ?? d.updatedAt)))})`;

/** Which machine builds it, said only while there are several: "on forge", "on ampere-1, emulated". */
export const builtWhere = ({ builtOn: on }: Deployment) => (on?.node ? `on ${on.node === SERVER ? "the server" : on.name}${on.emulated ? ", emulated" : ""}` : "");

export function statusDetail(d: Deployment, now: number): string {
  switch (d.state) {
    case "building":
      return `${since(d, now)} ${d.builtOn?.wait ?? builtWhere(d)}`.trimEnd();
    case "deploying":
      return d.step === "predeploy" ? statusText(d, now) : since(d, now);
    case "waiting":
      return "for checks";
    case "failed":
      return span(d.buildStartedAt, d.buildFinishedAt) !== undefined ? statusText(d, now) : (d.message ?? "");
    case "crashed":
      return `${ago(d.finishedAt ?? d.updatedAt, now)}${d.message ? ` · ${d.message}` : ""}`;
    case "cancelled":
      return ago(d.finishedAt ?? d.updatedAt, now);
    case "sleeping":
      return wakeFailure(d.state, d.message) ? d.message! : (/^(?:Sleeping: |Asleep, (?=paused))([^.]+)/.exec(d.message ?? "")?.[1]?.replace("paused: ", "paused, ") ?? "");
    case "draining":
      return keptDetail(d);
    case "queued":
    case "skipped":
      return "";
    case "paused":
      // The sheet shows the message in its own callout.
      return ago(d.updatedAt, now);
    case "active":
      return isStarting(d.state, d.message) ? startingStep(d.message) : statusText(d, now);
    default:
      return statusText(d, now);
  }
}

const span = (a?: string, b?: string) => (a && b ? Date.parse(b) - Date.parse(a) : undefined);

export function statusText(d: Deployment, now: number): string {
  const built = span(d.buildStartedAt, d.buildFinishedAt);
  switch (d.state) {
    case "building":
      return `${since(d, now)} ${d.builtOn?.wait ?? `${["Building", builtWhere(d)].filter(Boolean).join(" ")}...`}`;
    case "deploying":
      // Pre-deploy command (migrations): runs in the new image before traffic moves.
      if (d.step === "predeploy") return `(${duration(now - Date.parse(d.updatedAt))}) Running pre-deploy command...`;
      return `${since(d, now)} Deploying...`;
    case "queued":
      return "Queued";
    case "waiting":
      return "Waiting for checks...";
    case "failed":
      return built !== undefined ? `Build crashed in ${duration(built)}` : `Failed${d.message ? `: ${d.message}` : ""}`;
    case "crashed":
      return `Crashed ${ago(d.finishedAt ?? d.updatedAt, now)}${d.message ? ` · ${d.message}` : ""}`;
    case "cancelled":
      return `Aborted ${ago(d.finishedAt ?? d.updatedAt, now)}`;
    case "skipped":
      return "Skipped";
    case "draining":
      return keptDetail(d) ? `${isKept(d) ? "Kept" : "Draining"}, ${keptDetail(d)}` : "Draining...";
    case "sleeping":
      return wakeFailure(d.state, d.message) ? d.message! : isPausedAsleep(d.state, d.message) ? PAUSED_ASLEEP : "Sleeping";
    case "paused":
      return d.message || "Paused";
    default:
      if (isStarting(d.state, d.message) || silentReason(d.state, d.message)) return d.message!;
      return built !== undefined ? `Built in ${duration(built)}` : `Deployed ${ago(d.finishedAt ?? d.updatedAt, now)}`;
  }
}
