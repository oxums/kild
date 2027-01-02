// The deployment page (docs/18-ui-design.md "Deployment page") as a side
// sheet: details, the actions (redeploy, restart, rollback, abort), the build
// and runtime logs streamed live in the shared LogView, and the diff against
// the previous (or live) deployment. The open deployment, its tab and the log
// filter are in the URL (?dep=…&logs=…), so a link reopens the same view.
import { AlertTriangle, ArrowUpRight, Ban, Copy, Hammer, History, Pause, RotateCcw, RotateCw, Stethoscope, UserCog } from "lucide-react";
import { Link, useRouter, useSearch } from "@tanstack/react-router";
import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { getAction, runAction } from "@/actions/registry";
import { useQuery } from "@tanstack/react-query";
import { api } from "@/api/api";
import { qk, sessionQuery, useResource } from "@/api/queries";
import { PreviewRow } from "@/static/parts";
import type { ComponentInstance, Deployment } from "@/api/types";
import { gpuWait } from "@/gpu/logic";
import { cn } from "@/lib/cn";
import { ago, bytes, duration } from "@/lib/format";
import { isKept } from "@/lib/kept";
import { silentReason } from "@/lib/listen";
import { useTopic } from "@/live/LiveProvider";
import { useLogLines, type LogEntry } from "@/live/logs";
import { pullStore } from "@/live/pull";
import { decodeFilter, encodeFilter, isActive, type LogFilter } from "@/logs/filter";
import { foldProgress } from "@/logs/fold";
import { LogView } from "@/logs/LogView";
import { setLogFilter } from "@/logs/store";
import { Reveal } from "@/forms/widgets/common";
import { SettingText } from "@/settings/SettingLink";
import { getSetting, useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { inOrder } from "@/ui/in-order";
import { SpinnerScan } from "@/ui/spinners";
import { listenLook, StatusLine } from "@/ui/status";
import { Tabs } from "@/ui/tabs";
import { Tip } from "@/ui/tooltip";
import { closeDeployment, getDeploymentSheet, openDeployment, useDeploymentSheet, useSheetHost, type LogTab, type SheetTab } from "./panel-store";
import { useProjectOf } from "@/images/platforms";
import { LoginButton, loginFailure } from "@/registries/LoginOffer";
import { DeploymentFix } from "@/fixes/Suggestions";
import { DeploymentDiff } from "./DeploymentDiff";
import { fixPermissions, permHintVolume } from "./volume-perms";
import { isWakingMessage, wakeFailure } from "@/lib/wake";
import { useStatusText, WAITING } from "./DeploymentsTab";
import { PullCard } from "./PullCard";
import { RolloutBar } from "@/release/RolloutBar";
import { CiCard } from "@/forgebuild/CiCard";
import { RunnerFix, runnerFixOf } from "./runner-fix";
import { useOffered } from "@/buildlists/api";
import { BuiltWhy } from "@/buildlists/parts";
import { builds as isBuilt } from "@/cache/service";
import { LimitFix } from "@/buildlimits/LimitFix";
import { outOfMemory } from "@/buildlimits/logic";
import { SecurityTab, securityLabel, useDeploymentScan } from "@/scan/SecurityTab";
import { pausedNote } from "./runtime/logic";
import { PauseButton } from "./runtime/PauseButton";
import { SERVER } from "@/nodes/api";
import { useDeploymentPlaces } from "@/nodes/placement-queries";
import { DeploymentReplicas } from "@/nodes/Replicas";
import { NewBadge, useNewErrors } from "@/issues/NewBadge";
import { SourceMaps, useMapsTab } from "@/issues/SourceMaps";

export function DeploymentSheet() {
  useSheetHost();
  const open = useDeploymentSheet();
  // Keep the last content while the sheet animates out.
  const [shown, setShown] = useState(open);
  if (open && open !== shown) setShown(open);
  const rid = shown?.resourceId ?? "";
  useSheetUrl();
  const all = useQuery({ queryKey: qk.deployments(rid), queryFn: () => api.deployments(rid), enabled: !!rid }).data;
  const d = all?.find((x) => x.id === shown?.deploymentId);
  return (
    <Sheet
      open={!!open}
      onOpenChange={(o) => !o && closeDeployment()}
      title={d?.title ?? "Deployment"}
      description={d ? <span className="font-mono text-2xs">{d.id}</span> : undefined}
      className="w-[min(720px,calc(100vw-16px))]"
    >
      {shown && d && all ? <Body key={`${d.id}:${shown.tab}`} d={d} all={all} initialTab={shown.tab} /> : <div className="h-40" />}
    </Sheet>
  );
}

const IN_PROGRESS = new Set(["queued", "waiting", "building", "deploying"]);
/** States after which a deployment writes no more lines: its last step's stopwatch stops at the end. */
const ENDED = new Set(["removed", "failed", "crashed", "skipped", "cancelled"]);

function Body({ d, all, initialTab }: { d: Deployment; all: Deployment[]; initialTab?: SheetTab }) {
  const subject = { resourceId: d.resourceId, deploymentId: d.id };
  const [tab, setTab] = useState<LogTab | "diff" | "security" | "maps">(initialTab === "diff-live" ? "diff" : (initialTab ?? "build"));
  const writeUrl = useWriteUrl();
  useEffect(() => {
    if (tab !== "build" && tab !== "runtime") writeUrl(d.id, tab); // the logs write theirs with the filter
  }, [d.id, tab, writeUrl]);
  const scan = useDeploymentScan(d.id, d.environmentId).data;
  const components = useQuery({ queryKey: qk.components, queryFn: () => api.components(), enabled: !!d.containerBackend }).data;
  // A pull already under way (or one that failed) when the sheet opens; live events take over from here.
  useQuery({
    queryKey: qk.deploymentPull(d.id),
    queryFn: async () => {
      const p = await api.deploymentPull(d.id);
      if (p) pullStore.seed(p);
      return p;
    },
    enabled: IN_PROGRESS.has(d.state) || d.state === "failed",
    staleTime: Infinity,
  });
  const built = d.buildStartedAt && d.buildFinishedAt ? Date.parse(d.buildFinishedAt) - Date.parse(d.buildStartedAt) : undefined;
  const can = (id: string) => {
    const a = getAction(id);
    const r = a?.disabled?.({ selection: [], view: "canvas", targets: [], subject });
    return r || undefined;
  };
  const act = (id: string) => () => runAction(id, { subject }) as Promise<unknown> | undefined;
  // A failure's reason, shown as its own callout under the status.
  const waits = gpuWait(d.state, d.message);
  const silent = silentReason(d.state, d.message) ?? waits;
  const look = isWakingMessage(d.state, d.message) ? ({ label: "Waking…", tone: "building" } as const) : waits ? WAITING : listenLook(d.state, d.message);
  const why = silent ?? ((d.state === "failed" || d.state === "crashed" || wakeFailure(d.state, d.message)) && d.message ? d.message : "");
  const hint = permHintVolume(d.message);
  const runnerFix = runnerFixOf(why);
  const memoryFix = outOfMemory(why);
  const resource = useResource(d.environmentId, d.resourceId);
  const offered = useOffered(d.environmentId);
  const found = useNewErrors(d, true); // of a static site: from browsers
  const maps = useMapsTab(d, resource?.kind) || tab === "maps";
  // With several machines the replicas say where they are.
  const placed = useDeploymentPlaces(d.environmentId, d.id).length > 0;
  // The registry wants a login: the sheet to add one is a click away, and deploys again afterwards.
  const wantsLogin = loginFailure(why, resource?.source?.repo ? undefined : resource?.source?.image);
  const projectId = useProjectOf(d.environmentId);
  const hintVolume = hint && resource?.volumes.find((v) => v.mountPath === hint.path)?.id;
  return (
    <div ref={inOrder} className="flex flex-col gap-5">
      {/* Each row brings its own distance: a gap would be there twice around the block below while that is closed. */}
      <dl className="-mb-2 grid grid-cols-[auto_1fr] gap-x-6 text-[13px] [&>dd]:pb-2 [&>dt]:pb-2">
        <Row k="Status">
          <span className="flex min-w-0 items-center gap-2">
            <StatusLine state={d.state} label={d.state === "paused" && resource?.kind === "vm" ? "Off" : isKept(d) ? "Kept" : look?.label} tone={look?.tone} className="shrink-0" />
            {!why ? (
              <Detail d={d} />
            ) : (
              <span className="shrink-0 font-mono text-2xs text-fg-subtle">{ago(d.finishedAt ?? d.updatedAt)}</span>
            )}
          </span>
        </Row>
        {/* It opens when a deployment fails in front of somebody: the buttons below glide away from under the pointer. */}
        <div className="col-span-2 -mx-1.5">
          <Reveal show={!!why || d.state === "paused"}>
            <div className="flex flex-col gap-2 px-1.5 pb-2">
              {why && (
                // Why it failed reads as a sentence in a callout across the sheet, not squeezed beside the label.
                <div role="note" className={cn("flex gap-2 rounded-sm px-2.5 py-2 text-xs leading-[18px] text-pretty", silent ? "bg-warning/8" : "bg-danger/8")}>
                  <AlertTriangle aria-hidden size={14} className={cn("mt-0.5 shrink-0", silent ? "text-warning" : "text-danger")} />
                  <p className="min-w-0 text-fg-muted select-text">
                    <SettingText text={why} />
                  </p>
                </div>
              )}
              {why && runnerFix && <RunnerFix {...runnerFix} />}
              {memoryFix && (projectId ? <LimitFix found={memoryFix} projectId={projectId} environmentId={d.environmentId} onRedeploy={act("deployment.redeploy")} /> : <div className="min-h-7" />)}
              {why && !runnerFix && !hintVolume && <DeploymentFix d={d} />}
              {why && d.state !== "sleeping" && (
                <div className="-mt-1">
                  <Button size="xs" variant="ghost" icon={Stethoscope} onClick={act("deployment.diagnose")}>
                    Diagnose with the assistant
                  </Button>
                </div>
              )}
              {wantsLogin && (
                <div className="-mt-1">
                  <LoginButton {...wantsLogin} projectId={projectId} deploy={{ resourceId: d.resourceId, name: resource?.name ?? "it" }} />
                </div>
              )}
              {d.state === "paused" && (
                // Who paused it, and the one surprise: a new deploy builds but doesn't start either.
                <div role="note" className="flex gap-2 rounded-sm bg-paused/8 px-2.5 py-2 text-xs leading-[18px] text-pretty">
                  <Pause aria-hidden size={14} fill="currentColor" className="mt-0.5 shrink-0 text-paused" />
                  <p className="min-w-0 text-fg-muted select-text">{pausedNote(d.message, resource?.kind === "vm")}</p>
                </div>
              )}
            </div>
          </Reveal>
        </div>
        {resource?.kind === "static" && <PreviewRow siteId={d.resourceId} deploymentId={d.id} />}
        <Row k="Revision">
          <span className="font-mono text-xs">#{d.revision}</span>
        </Row>
        {d.commitSha && (
          <Row k="Commit">
            <button type="button" onClick={act("deployment.copy_sha")} className="font-mono text-xs text-fg-muted hover:text-fg">
              {d.commitSha.slice(0, 7)}
            </button>
          </Row>
        )}
        {d.builtOn && (d.builtOn.node || !d.builtOn.wait?.startsWith("Waiting for other builds")) && (
          // The row is there while it waits too: what is below it stays where it is once a machine begins.
          // Not for the queue of the only machine, which has no row afterwards either.
          <Row k="Built on">
            <span className="flex min-h-6 flex-wrap items-center gap-x-1.5">
              {d.builtOn.node ? <BuiltOn on={d.builtOn} /> : <span className="font-mono text-xs text-fg-subtle">no machine yet</span>}
              <BuiltWhy deploymentId={d.id} node={d.builtOn.node} />
            </span>
          </Row>
        )}
        {/* These two are there from the start: what is below them stays where it is when the build ends. */}
        {(built !== undefined || (builds(d) && IN_PROGRESS.has(d.state))) && (
          <Row k="Build time">
            <span className="font-mono text-xs tabular">
              {built === undefined ? <span className="text-fg-subtle">{d.buildStartedAt ? "building…" : "–"}</span> : duration(built)}
              {built !== undefined && !!d.builtOn?.saved && (
                <span className="text-fg-subtle">{`, ${bytes(d.builtOn.sent ?? 0, 1)} sent and ${bytes(d.builtOn.saved, 1)} from ${d.builtOn.savedFrom}`}</span>
              )}
            </span>
          </Row>
        )}
        {(d.imageDigest || (builds(d) && IN_PROGRESS.has(d.state))) && (
          <Row k="Image">
            <span className="truncate font-mono text-xs text-fg-muted" title={d.imageDigest}>
              {d.imageDigest ? `${d.imageDigest.slice(0, 19)}…` : "–"}
            </span>
          </Row>
        )}
        <Row k="Created">
          <span title={new Date(d.createdAt).toLocaleString()}>
            {ago(d.createdAt)}
            {d.triggeredBy && (
              <span className="text-fg-subtle" title={d.triggeredByName ? d.triggeredBy : undefined}>
                {" "}by {d.triggeredByName || d.triggeredBy}
              </span>
            )}
          </span>
        </Row>
        {((d.node && !placed) || d.containerBackend || d.architecture) && (
          <Row k="Runtime">
            <span className="flex flex-wrap items-baseline gap-x-2 font-mono text-xs">
              {d.node && !placed && <span title="Server">{d.node}</span>}
              {d.containerBackend && (
                <span className="text-fg-muted" title="Container backend">
                  {backendLabel(d.containerBackend, components)}
                </span>
              )}
              {d.architecture && (
                <span className="text-fg-muted" title="Architecture">
                  {d.architecture}
                </span>
              )}
              {d.emulated && (
                <span
                  className="self-center rounded-full bg-warning/15 px-1.5 font-sans text-[10px] leading-4 font-medium text-warning"
                  title="Built for another processor than the machine's and run under emulation (QEMU): several times slower. Pick the machine's architecture in the service's Resources settings, or add a node with this one, to run it natively."
                >
                  emulated
                </span>
              )}
            </span>
          </Row>
        )}
      </dl>

      <div className="flex flex-wrap gap-2">
        <Button size="sm" icon={RotateCw} onClick={act("deployment.redeploy")}>
          Redeploy
        </Button>
        {offered && isBuilt(resource) && (
          <Button size="sm" variant={why.startsWith("Nothing was built") ? "primary" : undefined} icon={Hammer} onClick={act("deployment.build_elsewhere")}>
            Build elsewhere…
          </Button>
        )}
        <Tip content={can("deployment.restart")}>
          <span>
            <Button size="sm" icon={RotateCcw} disabled={!!can("deployment.restart")} onClick={act("deployment.restart")}>
              Restart
            </Button>
          </span>
        </Tip>
        <PauseButton d={d} />
        <Tip content={can("deployment.rollback")}>
          <span>
            <Button size="sm" icon={History} disabled={!!can("deployment.rollback")} onClick={act("deployment.rollback")}>
              Rollback to this
            </Button>
          </span>
        </Tip>
        {hintVolume && (
          // D71: it died writing a root-owned volume; the fix is one click away.
          <Button size="sm" variant="outline" icon={UserCog} onClick={() => void fixPermissions(d.environmentId, hintVolume)}>
            Fix permissions of {hint!.name}…
          </Button>
        )}
        {IN_PROGRESS.has(d.state) && (
          <Button size="sm" variant="danger" icon={Ban} onClick={act("deployment.abort")}>
            Abort
          </Button>
        )}
        <span className="flex-1" />
        {d.commitSha && (
          <Button size="sm" variant="ghost" icon={Copy} onClick={act("deployment.copy_sha")}>
            Copy SHA
          </Button>
        )}
        <Tip content={can("deployment.open_commit")}>
          <span>
            <Button size="sm" variant="ghost" iconRight={ArrowUpRight} disabled={!!can("deployment.open_commit")} onClick={act("deployment.open_commit")}>
              Commit
            </Button>
          </span>
        </Tip>
      </div>

      <DeploymentReplicas envId={d.environmentId} deploymentId={d.id} />
      <RolloutBar envId={d.environmentId} deploymentId={d.id} />
      <CiCard d={d} />

      <div className="relative flex flex-col gap-2">
        <Tabs
          aria-label="Deployment logs"
          className={cn("overflow-x-auto overflow-y-hidden [scrollbar-width:none]", found.open > 0 && "mr-12")}
          value={tab}
          onChange={setTab}
          items={[
            { value: "build", label: builds(d) ? "Build logs" : "Deploy logs" },
            { value: "runtime", label: "Runtime logs" },
            { value: "diff", label: "Diff" },
            // A machine has no image that could be scanned (core/scan).
            ...(resource?.kind === "vm" ? [] : [{ value: "security" as const, label: securityLabel(scan) }]),
            // Last: it comes once it is known that there is something to see, and moves no other.
            ...(maps ? [{ value: "maps" as const, label: "Source maps" }] : []),
          ]}
        />
        <NewBadge d={d} {...found} />
        {tab === "security" ? (
          <SecurityTab d={d} />
        ) : tab === "maps" ? (
          <SourceMaps d={d} />
        ) : tab === "diff" ? (
          <DeploymentDiff d={d} all={all} initialBase={initialTab === "diff-live" ? "live" : "previous"} />
        ) : (
          <>
            <DeploymentLogs d={d} tab={tab} onFilter={(f) => writeUrl(d.id, tab, f)} />
            <PullCard deploymentId={d.id} />
          </>
        )}
      </div>
    </div>
  );
}

/** The machine that built the image, with a way to its page for who may see that. */
function BuiltOn({ on }: { on: NonNullable<Deployment["builtOn"]> }) {
  const role = useQuery(sessionQuery).data?.user.role;
  const name = on.node === SERVER ? "server" : on.name;
  return (
    <span className="flex flex-wrap items-baseline gap-x-2 font-mono text-xs">
      {role === "owner" || role === "admin" ? (
        <Link to="/settings/nodes" search={{ node: on.node }} className="k-ring rounded-xs underline decoration-fg-faint underline-offset-2 outline-none transition-colors duration-150 hover:decoration-current">
          {name}
        </Link>
      ) : (
        <span>{name}</span>
      )}
      <span className="text-fg-muted" title="Architecture">
        {on.architecture}
      </span>
      {on.emulated && (
        <span
          className="self-center rounded-full bg-warning/15 px-1.5 font-sans text-[10px] leading-4 font-medium text-warning"
          title="Built for another processor than the machine's, with emulation (QEMU): several times slower. Let a machine with that processor build, in Settings, Nodes, to build it natively."
        >
          emulated
        </span>
      )}
    </span>
  );
}

/** A container instance id as people know it: "Containers (c/container)", or the agent's built-in one. */
function backendLabel(id: string, components: ComponentInstance[] | undefined): string {
  const c = components?.find((x) => x.id === id);
  if (c) return c.name === c.component ? c.component : `${c.name} (${c.component})`;
  return id.startsWith("agent:") ? `c/${id.slice(6)} (agent)` : id;
}

/** One line whatever it says, as what is below must not move while it changes. The build log says why a build waits, in full. */
function Detail({ d }: { d: Deployment }) {
  const text = useStatusText(d, true);
  return (
    <span title={text} className="min-w-0 truncate font-mono text-2xs text-fg-subtle">
      {text}
    </span>
  );
}

function Row({ k, children }: { k: string; children: ReactNode }) {
  return (
    <>
      <dt className="text-fg-subtle">{k}</dt>
      <dd className="min-w-0">{children}</dd>
    </>
  );
}

/** Whether this deployment builds; an image deployment only pulls and starts, so its first
 *  tab is "Deploy logs" with Kild's system lines (pull, start, health check). */
const builds = (d: Deployment) => !!(d.repoUrl || d.buildStartedAt || d.state === "building");

/** Lines of one log tab, by stream: builder output is build, process output is runtime;
 *  Kild's own system lines go to whichever phase they were written in. Splitting by time
 *  alone put every line in Build when buildFinishedAt was missing. */
function splitLines(all: readonly LogEntry[], d: Deployment, tab: LogTab): LogEntry[] {
  if (!builds(d)) return all.filter((l) => l.deploymentId === d.id && (l.stream === "system") === (tab === "build"));
  // shortcut: the server doesn't record buildFinishedAt yet, so the last builder line marks the
  // end of the build once the deployment has moved past it; drop this when it does.
  const lastBuild = all.reduce((t, l) => (l.deploymentId === d.id && l.stream === "build" ? Math.max(t, l.timeMs) : t), -Infinity);
  const end = d.buildFinishedAt ? Date.parse(d.buildFinishedAt) : d.state === "queued" || d.state === "waiting" || d.state === "building" ? Infinity : lastBuild;
  const isBuild = (l: LogEntry) => l.stream === "build" || (l.stream === "system" && l.timeMs <= end);
  return all.filter((l) => l.deploymentId === d.id && isBuild(l) === (tab === "build"));
}

function DeploymentLogs({ d, tab, onFilter }: { d: Deployment; tab: LogTab; onFilter: (f: LogFilter) => void }) {
  useTopic(`resource.${d.resourceId}.logs`);
  const { lines: ringLines } = useLogLines(d.resourceId);
  const fold = useSetting("ui.logs.fold_progress");
  const lines = useMemo(() => {
    const all = splitLines(ringLines, d, tab);
    return fold && tab === "build" ? foldProgress(all) : all;
  }, [ringLines, d, tab, fold]);
  const [waited, setWaited] = useState(false);
  useEffect(() => {
    const t = setTimeout(() => setWaited(true), getSetting("ui.live.pill_delay"));
    return () => clearTimeout(t);
  }, []);
  const live = IN_PROGRESS.has(d.state);
  const what = tab === "runtime" ? "runtime" : builds(d) ? "build" : "deploy";
  return (
    <LogView
      key={`${d.id}:${tab}`}
      viewKey={`${d.id}:${tab}`}
      lines={lines}
      resourceId={d.resourceId}
      deploymentStart={Date.parse(d.createdAt)}
      deploymentEnd={ENDED.has(d.state) ? Date.parse(d.finishedAt ?? d.updatedAt) : undefined}
      name={`${d.title || d.resourceId} ${what} #${d.revision}`}
      onFilterChange={onFilter}
      loadOlder={async (beforeSeq, q) => splitLines(await api.logs(d.resourceId, { ...q, beforeSeq, deploymentId: d.id }), d, tab)}
      empty={
        <div className="flex flex-col items-center gap-2 text-xs text-fg-subtle">
          {live || !waited ? <SpinnerScan size={20} className="text-fg-muted" /> : null}
          {live ? `Waiting for ${what} output…` : waited ? `No ${what} output kept for this deployment.` : "Fetching logs…"}
        </div>
      }
    />
  );
}

// ---- URL: ?dep=<deployment>[:runtime|:diff|:security|:maps]&logs=<filter> ----

interface SheetSearch {
  sel?: string;
  dep?: string;
  logs?: string;
}

function useWriteUrl() {
  const router = useRouter();
  const search = useSearch({ strict: false }) as SheetSearch;
  const drawn = useRef(search);
  useEffect(() => {
    drawn.current = search;
  }, [search]);
  return (depId: string, tab: SheetTab, f?: LogFilter) => {
    if (getDeploymentSheet()?.deploymentId !== depId) return; // it is closing: the address may be another page's already
    const dep = tab === "build" ? depId : `${depId}:${tab}`;
    const logs = f && (isActive(f) || f.only || f.regex || f.caseSensitive) ? encodeFilter(f) : undefined;
    const at = router.latestLocation.search as SheetSearch;
    if (at.dep === dep && at.logs === logs) return;
    // Back, Forward or another service, not drawn yet: the address is no longer this sheet's.
    if (at.sel !== drawn.current.sel || (!at.dep && drawn.current.dep?.split(":")[0] === depId)) return;
    void router.navigate({ to: ".", search: (s) => ({ ...s, dep, logs }), replace: true });
  };
}

/** Opens the sheet from the URL on load, clears the URL when it closes, and follows Back and Forward. */
function useSheetUrl() {
  const search = useSearch({ strict: false }) as SheetSearch;
  const router = useRouter();
  const open = useDeploymentSheet();
  const was = useRef<{ open: boolean; dep?: string }>(null);
  useEffect(() => {
    // The address itself: what is drawn is a step behind it, and a sheet closed within that step would open again.
    const { sel, dep, logs } = router.latestLocation.search as SheetSearch;
    const before = was.current;
    was.current = { open: !!open, dep };
    if (getDeploymentSheet()) { // not open: StrictMode runs this twice before it is drawn
      if (before?.dep && !dep) closeDeployment(); // Back or Forward: the address has none any more
      return;
    }
    // Closed by hand. An address that had none before, and has one now, is Back or Forward again.
    if (dep && before && (before.open || before.dep === dep)) {
      was.current = { open: false }; // gone with this, also while it is still drawn: another one may open meanwhile
      return void router.navigate({ to: ".", search: (s) => ({ ...s, dep: undefined, logs: undefined }), replace: true });
    }
    const rid = sel?.split(",")[0];
    if (!dep || !rid) return;
    const [depId, t] = dep.split(":");
    if (t === "maps" || t === "diff" || t === "security") return openDeployment(rid, depId!, t);
    const tab: LogTab = t === "runtime" ? "runtime" : "build";
    if (logs) setLogFilter(`${depId}:${tab}`, decodeFilter(logs));
    openDeployment(rid, depId!, tab);
  }, [open, search.dep, search.logs, search.sel, router]);
}
