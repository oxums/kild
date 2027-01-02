// One run in full, at ?run=<id>: where it is, what is in its way, its steps on
// a time axis, and the one thing that helps now as the main button.
import { ArrowRightToLine, Ban, CirclePause, CirclePlay, Play, RotateCcw, Waypoints, Workflow as FlowIcon } from "lucide-react";
import { AgentIcon } from "@/assistant/AgentIcon";
import { useMemo, useState, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { Problem } from "@/data/parts";
import { MoreButton, Note, Sha } from "@/issues/parts";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { CopyButton } from "@/panel/CopyButton";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Chip } from "@/team/parts";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { errorLine, isOver, isUndoing, NO_KEY, num, runs, mainAction, nameOf, oneLine, says, shortId, atStep, stateOf, undoneText } from "./logic";
import { holds } from "./Line";
import { runMenu, type FlowUi } from "./menus";
import * as ops from "./ops";
import { GuideLink, HELP, StatusGlyph, useClock } from "./parts";
import { knownRun, useRun } from "./queries";
import { Timeline } from "./Timeline";
import type { RunAction, WorkflowRunView, WorkflowTurn, WorkflowVersion } from "./types";

interface Props {
  ui: FlowUi;
  id: string | undefined;
  onClose(): void;
}

export function RunSheet({ ui, id, onClose }: Props) {
  // What was shown stays while the sheet slides out.
  const [last, setLast] = useState(id);
  if (id && id !== last) setLast(id);
  // What a list has of it: its name and place are there before the answer.
  const known = useMemo(() => (last ? knownRun(ui.projectId, last) : undefined), [ui.projectId, last]);
  const q = useRun(ui.projectId, last, !!id);
  const r = q.data;
  const gone = q.error instanceof ApiError && q.error.status === 404;
  const head = gone ? undefined : (r ?? known);
  return (
    <Sheet
      open={!!id}
      onOpenChange={(o) => !o && onClose()}
      className="w-[min(780px,calc(100vw-16px))]"
      title={
        head ? (
          <span onContextMenu={(e) => openContextMenu(e, () => runMenu(r ?? head, ui, true))} className="line-clamp-2 wrap-anywhere">
            {oneLine(head.workflow, 120)}
          </span>
        ) : (
          "Run"
        )
      }
      // Its line is there without it too, so what comes moves nothing.
      description={head ? <span className="line-clamp-1 wrap-anywhere">{`${head.serviceName} in ${ui.envName(head.environmentId)}`}</span> : "\u00a0"}
      footer={r && !gone && <Actions r={r} ui={ui} />}
    >
      {gone ? (
        <EmptyState
          icon={FlowIcon}
          title="This run is gone"
          body="It was deleted, or it ended longer ago than workflows.retention. Or you may not see its environment."
          action={
            <Button size="sm" onClick={onClose}>
              Show the list
            </Button>
          }
        />
      ) : r ? (
        <Body key={r.id} r={r} ui={ui} />
      ) : q.isError ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : (
        <div className="flex flex-col gap-4" aria-busy aria-label="Loading the run">
          <Skeleton className="h-6 w-56" />
          <Skeleton className="h-16" />
          <Skeleton className="h-64" />
        </div>
      )}
    </Sheet>
  );
}

const BUTTON: Record<RunAction, [string, typeof Ban]> = {
  retry: ["Retry", RotateCcw],
  resume: ["Continue", CirclePlay],
  pause: ["Pause", CirclePause],
  rerun: ["Run again", Play],
  move: ["Move to the current version", ArrowRightToLine],
  cancel: ["Cancel", Ban],
};

/** Somebody who may only look gets the reason in place of buttons that would refuse. */
function Actions({ r, ui }: { r: WorkflowRunView; ui: FlowUi }) {
  const no = r.canAct ? false : ui.no(r.environmentId) || "You may see this run, but not change it. That needs the deployer role.";
  const main = mainAction(r);
  const do_ = (a: RunAction) => () => ops.act(ui.projectId, r, a).then((v) => void (v && a === "rerun" && ui.open(v.id)));
  const [label, icon] = BUTTON[main];
  return (
    <>
      {/* store-read-ok: r is what the menu looks up, from the query this sheet follows, so it changes with it */}
      <MoreButton name={nameOf(r)} entries={runMenu(r, ui, true)} />
      <Button size="sm" variant="ghost" icon={AgentIcon} className="max-sm:hidden" onClick={() => ops.lookInto(ui.projectId, r)}>
        Look into it
      </Button>
      {r.traceId && (
        <Button size="sm" variant="ghost" icon={Waypoints} className="max-sm:hidden" onClick={() => ops.showTrace(ui.projectId, r.traceId!)}>
          Trace
        </Button>
      )}
      <span className="min-w-0 flex-1 text-2xs text-pretty text-fg-subtle">{no}</span>
      {!no && (
        <>
          {!isOver(r) && (
            <Button size="sm" icon={Ban} onClick={do_("cancel")}>
              Cancel
            </Button>
          )}
          <Button size="sm" variant={main === "pause" || main === "rerun" ? "secondary" : "primary"} icon={icon} onClick={do_(main)}>
            {label}
          </Button>
        </>
      )}
    </>
  );
}

function Body({ r, ui }: { r: WorkflowRunView; ui: FlowUi }) {
  // Only what goes on needs a clock that ticks.
  const clock = useSetting("ui.workflows.clock");
  const now = useClock(isOver(r) ? 60_000 : clock);
  const scope = `project:${ui.projectId}`;
  const due = r.nextAt ? Date.parse(r.nextAt) <= now : r.status === "running";
  // Somebody ended the undoing: what is left is said in full below.
  const rest = isOver(r) && (r.undo === "partly" || r.status === "failed" || / not undone: /.test(r.reason ?? "")) ? r.reason : undefined;
  const said = r.status === "stopped" || r.status === "failed" || rest ? "" : says(r, now).replace(stateOf(r), "").replace(/^, /, "").trim();
  return (
    <div className="flex flex-col gap-4">
      <div className="flex min-h-6 min-w-0 items-center gap-2">
        <StatusGlyph status={r.status} size={16} />
        <span className="shrink-0 font-medium text-fg">{stateOf(r)}</span>
        {undoneText(r) && <Chip tone={r.undo === "partly" ? "warn" : "neutral"}>{undoneText(r)}</Chip>}
        <span className={cn("tabular min-w-0 text-fg-muted", r.status === "waiting" || r.status === "running" ? "shrink-0" : "truncate")}>{said === "Waits" ? "" : said.replace(/^Waits for/, "for")}</span>
        {!isOver(r) && r.now && (
          <span className="min-w-0 truncate font-mono text-xs text-fg-subtle" title={atStep(r)}>
            {oneLine(atStep(r)!, 80)}
          </span>
        )}
      </div>
      {/* Also while it is tried again: then it is why nothing seems to happen. */}
      {(r.status === "failed" || r.status === "running" || isUndoing(r)) && r.error && (
        <p className="-mt-2 max-h-24 overflow-y-auto font-mono text-xs leading-[18px] text-danger select-text wrap-anywhere">
          {errorLine(r.error)}
          {r.error.step && <span className="text-fg-subtle"> in {oneLine(r.error.step, 60)}</span>}
        </p>
      )}
      {rest && <Note tone="warn"><SettingText text={`${rest[0]!.toUpperCase()}${rest.slice(1)}.`} scope={scope} /></Note>}
      {r.status === "stopped" && (
        <Note tone="warn">
          <SettingText text={r.reason ?? "It cannot go on by itself."} scope={scope} /> <GuideLink to={HELP.stopped}>What to do</GuideLink>
        </Note>
      )}
      {r.held && (
        <Note tone="warn">
          {due && <span className="font-medium text-fg">It is due, and waits.</span>} <SettingText text={r.held} scope={scope} /> <GuideLink to={HELP.paused}>What to do</GuideLink>
        </Note>
      )}
      {r.turn && <Turn r={r} t={r.turn} now={now} ui={ui} />}
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] items-baseline gap-x-6 gap-y-1.5 text-xs">
        <Row k="Started">
          <span title={new Date(r.createdAt).toLocaleString()}>{ago(r.createdAt, now)}</span>
          {r.parentId ? <Other id={r.parentId} ui={ui} say="by" /> : r.originId ? <Other id={r.originId} ui={ui} say="again, from" /> : null}
        </Row>
        {(r.version || r.deploymentId) && (
          <Row k="Version">
            {r.version ? (
              <button type="button" onClick={() => ops.openDep(ui.projectId, r.environmentId, r.serviceId, r.version!.id)} className="min-w-0 rounded-xs outline-none hover:text-accent k-ring">
                <Sha d={{ ...r.version, count: 0 }} />
              </button>
            ) : (
              <span className="text-fg-subtle">Deleted</span>
            )}
            {!isOver(r) && <Stands v={r.version} current={r.current} />}
          </Row>
        )}
        {r.key && (
          <Row k="Key">
            <span className="min-w-0 truncate font-mono select-text" title={r.key}>
              {r.key}
            </span>
          </Row>
        )}
        <Row k="Id">
          <span className="min-w-0 truncate font-mono text-fg-muted select-text">{r.id}</span>
          <CopyButton text={r.id} what="the id" className="-my-1" />
        </Row>
      </dl>
      <Timeline r={r} now={now} ui={ui} />
    </div>
  );
}

/** Who is before it, and who has the places it waits for. */
function Turn({ r, t, now, ui }: { r: WorkflowRunView; t: WorkflowTurn; now: number; ui: FlowUi }) {
  const limits = { limit: { atOnce: t.most, total: t.most, per: t.per }, rate: { starts: t.most ?? 0, everyMs: t.everyMs ?? 0, per: t.per } };
  return (
    <Note
      action={
        <Button size="xs" onClick={() => ui.show({ line: `${r.serviceId}/${r.workflow}` })}>
          Who waits
        </Button>
      }
    >
      <span className="tabular">
        {holds(t, limits, t.key && t.key !== NO_KEY ? oneLine(t.key, 40) : "", now)}. {t.before ? `${runs(t.before)} ${t.before === 1 ? "is" : "are"} before it.` : "It is the next one."}
      </span>{" "}
      {t.running.length > 0 && (
        <>
          Running:{" "}
          {t.running.slice(0, 3).map((id) => (
            <span key={id}>
              <Other id={id} say="" ui={ui} />{" "}
            </span>
          ))}
          {t.running.length > 3 && `and ${num(Math.max(t.most ?? 0, t.running.length) - 3)} more`}
        </>
      )}
    </Note>
  );
}

const Row = ({ k, children }: { k: string; children: ReactNode }) => (
  <>
    <dt className="text-fg-subtle">{k}</dt>
    <dd className="flex min-w-0 items-baseline gap-1.5 text-fg">{children}</dd>
  </>
);

const Other = ({ id, say, ui }: { id: string; say: string; ui: FlowUi }) => (
  <span className="text-fg-subtle">
    {say}{" "}
    <button type="button" onClick={() => ui.open(id)} className="rounded-xs font-mono text-accent outline-none hover:underline k-ring">
      {shortId(id)}
    </button>
  </span>
);

const KEPT: Record<NonNullable<WorkflowVersion["kept"]>, [string, string]> = {
  finishing: ["Ends its steps", "It was replaced just now, and ends the steps that run in it."],
  asleep: ["Asleep", "A newer version is live. This one is kept for its runs, and starts when one of them goes on."],
  waking: ["Starts", "A newer version is live. This one starts for its runs."],
  awake: ["Older version", "A newer version is live. This one runs for its runs alone."],
};
/** How its version stands, when it is not the one new runs begin in. */
function Stands({ v, current }: { v?: WorkflowVersion; current?: WorkflowVersion }) {
  const [label, tip] = v?.kept ? KEPT[v.kept] : v && current && v.id !== current.id ? ["Older version", "New runs begin in a newer one."] : [];
  return label ? (
    <Tip content={tip}>
      <span className="inline-flex self-center">
        <Chip>{label}</Chip>
      </span>
    </Tip>
  ) : null;
}
