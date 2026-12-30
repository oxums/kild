// One error in full, at ?issue=<id>: what Kild knows about it, its stack trace,
// when it occurred next to the deployments, and the last occurrences.
import { Bug, Check, ChevronDown, ChevronRight, EyeOff, RotateCcw, ScrollText, UserRound, Waypoints } from "lucide-react";
import { AgentIcon } from "@/assistant/AgentIcon";
import { Link } from "@tanstack/react-router";
import { motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { Problem } from "@/data/parts";
import { CopyButton } from "@/panel/CopyButton";
import { FixCard } from "@/fixes/FixHint";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { SettingText } from "@/settings/SettingLink";
import { Chip } from "@/team/parts";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { Chart } from "./Chart";
import { useIssueUi } from "./dialogs";
import { full, hintOf, ignoredFor, nameOf, noEdit, noLogs, placeOf, times } from "./logic";
import { assignEntries, ignoreEntries, issueMenu, resolveEntries, type IssueUi } from "./menus";
import * as ops from "./ops";
import { MoreButton, Note, Sha, StatusChips, Who } from "./parts";
import { useIssue, useIssueEvents } from "./queries";
import { Before, Tags } from "./Report";
import { visitorOf } from "./sdk";
import { Fold, Printed, Trace } from "./Trace";
import type { IssueDetail, IssueEvent, IssueView } from "./types";

interface Props {
  projectId: string;
  id: string | undefined;
  /** What the list below has of it: its name, its place and what can be done are there before the answer. */
  known(id: string): IssueView | undefined;
  now: number;
  onClose(): void;
}

export function IssueSheet({ projectId, id, known, now, onClose }: Props) {
  // What was shown stays while the sheet slides out.
  const [last, setLast] = useState(id);
  if (id && id !== last) setLast(id);
  const q = useIssue(projectId, last, !!id);
  const { ui, dialogs } = useIssueUi(projectId);
  const i = q.data;
  const gone = q.error instanceof ApiError && q.error.status === 404;
  const head = gone ? undefined : (i ?? (last ? known(last) : undefined));
  return (
    <>
      <Sheet
        open={!!id}
        onOpenChange={(o) => !o && onClose()}
        className="w-[min(720px,calc(100vw-16px))]"
        title={head ? <span onContextMenu={(e) => openContextMenu(e, () => issueMenu(head, ui, undefined, onClose))} className="line-clamp-2 wrap-anywhere">{head.other ? "Other errors" : nameOf(head)}</span> : "Error"}
        // Its line is there without it too, so what comes moves nothing.
        description={head ? <span className="line-clamp-2 wrap-anywhere" title={placeOf(head)}>{`${head.serviceName} in ${head.environmentName}${head.function || head.file ? `, ${placeOf(head)}` : ""}`}</span> : "\u00a0"}
        footer={head && <Actions i={head} ui={ui} onClose={onClose} />}
      >
        {gone ? (
          <EmptyState
            icon={Bug}
            title="This error is gone"
            body="It was deleted, merged into another one, or not seen for longer than issues.retention. Or you may not read the logs of its environment."
            action={
              <Button size="sm" onClick={onClose}>
                Show the list
              </Button>
            }
          />
        ) : i ? (
          <Body key={i.id} i={i} ui={ui} now={now} onLeave={onClose} />
        ) : q.isError ? (
          <Problem error={q.error} onRetry={() => q.refetch()} />
        ) : (
          <div className="flex flex-col gap-4" aria-busy aria-label="Loading the error">
            <Skeleton className="h-24" />
            <Skeleton className="h-64" />
            <Skeleton className="h-28" />
          </div>
        )}
      </Sheet>
      {dialogs}
    </>
  );
}

/** What the sheet does. Somebody who may only read gets the reason in place of buttons that would refuse. */
function Actions({ i, ui, onClose }: { i: IssueView; ui: IssueUi; onClose(): void }) {
  const no = noEdit([i]);
  const list = [i];
  return (
    <>
      {/* store-read-ok: i is what the menu looks up, from the query this sheet follows, so it changes with it */}
      <MoreButton name={nameOf(i)} entries={issueMenu(i, ui, undefined, onClose)} />
      <Button
        size="sm"
        variant="ghost"
        icon={AgentIcon}
        onClick={() => {
          onClose(); // the conversation opens where the sheet is
          ops.lookInto(ui.projectId, i);
        }}
      >
        Look into it
      </Button>
      <span className="min-w-0 flex-1 text-2xs text-pretty text-fg-subtle">{no}</span>
      {!no && (
        <>
          {i.status === "ignored" ? null : (
            <DropdownMenu
              align="end"
              side="top"
              trigger={
                <Button size="sm" icon={EyeOff} iconRight={ChevronDown}>
                  Ignore
                </Button>
              }
              entries={ignoreEntries(list, ui)}
            />
          )}
          {i.status !== "open" && (
            <Button size="sm" variant={i.status === "resolved" ? "primary" : "secondary"} icon={RotateCcw} onClick={() => ops.reopen(ui.projectId, list)}>
              {i.status === "resolved" ? "Reopen" : "Stop ignoring"}
            </Button>
          )}
          {i.status !== "resolved" && (
            <span className="inline-flex">
              <Button size="sm" variant="primary" icon={Check} className="rounded-r-none" onClick={() => ops.resolve(ui.projectId, list)} title="In the running deployment">
                Resolve
              </Button>
              <DropdownMenu align="end" side="top" trigger={<IconButton label="Resolved where?" variant="primary" size="icon-sm" icon={ChevronDown} className="ml-px rounded-l-none rounded-r-sm" />} entries={resolveEntries(list, ui)} />
            </span>
          )}
        </>
      )}
    </>
  );
}

function Body({ i, ui, now, onLeave }: { i: IssueDetail; ui: IssueUi; now: number; onLeave(): void }) {
  const at = (iso: string) => new Date(iso).toLocaleString();
  const report = i.latest?.report;
  const visitor = report && visitorOf(report);
  const maps = i.latest?.deployment ?? i.lastIn;
  const status = i.status === "ignored" ? `Ignored ${ignoredFor(i, now)}` : i.status === "resolved" ? "Resolved" : "Open";
  return (
    <div className="flex flex-col gap-5">
      {i.type && i.message && <p className="max-h-40 overflow-y-auto font-mono text-xs leading-[18px] whitespace-pre-wrap text-fg select-text wrap-anywhere">{i.message}</p>}
      {i.other && (
        <Note>
          <span className="font-medium text-fg">Too many kinds to list.</span>{" "}
          <SettingText
            text="This service printed more new kinds of errors in an hour than issues.new.max_per_hour allows, so the rest is counted here together. Mostly each message has something in it that never repeats, such as a file name or a customer's name. Print it as a field of its own, or throw an exception, so that the stack trace decides. If they really are that many, raise issues.new.max_per_hour."
            scope={`project:${ui.projectId}`}
          />
        </Note>
      )}
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] items-baseline gap-x-6 gap-y-2">
        <Row k="Status">
          <span className="flex min-h-5 flex-wrap items-center gap-2">
            {status}
            {i.resolvedIn && i.status === "resolved" && (
              <span className="text-fg-subtle">
                in <Sha d={i.resolvedIn} className="inline-block align-bottom" />
              </span>
            )}
            {i.status !== "ignored" && <StatusChips i={i} now={now} />}
          </span>
        </Row>
        <Row k="Occurred">
          <span className="tabular">{times(i.count)}</span>
        </Row>
        <Row k="First seen">
          <Seen iso={i.firstSeen} now={now} title={at(i.firstSeen)} dep={i.firstIn} />
        </Row>
        <Row k="Last seen">
          <Seen iso={i.lastSeen} now={now} title={at(i.lastSeen)} dep={i.lastIn} />
        </Row>
        {/* What tells most about an error of a page stands above its trace, as in Sentry's highlights. */}
        {report?.page && (
          <Row k={report.fromBrowser ? "Page" : "Request"}>
            <span className="flex min-w-0 items-center gap-1">
              <span className="min-w-0 truncate font-mono text-xs select-text" title={report.page}>
                {report.page}
              </span>
              <CopyButton text={report.page} what="the address" className="-my-1" />
            </span>
          </Row>
        )}
        {visitor && <Row k={report.fromBrowser ? "Visitor" : "Runs on"}>{visitor}</Row>}
        {report?.release && (
          <Row k="Release">
            <span className="block truncate font-mono text-xs select-text" title={report.release}>
              {report.release}
            </span>
          </Row>
        )}
        <Row k="Assigned to">
          {i.canEdit ? (
            <DropdownMenu
              trigger={
                <Button size="xs" variant="ghost" iconRight={ChevronDown} className="-my-0.5 -ml-2">
                  <Assignee i={i} />
                </Button>
              }
              entries={assignEntries([i], ui)}
            />
          ) : (
            <span className="flex h-5 items-center gap-1.5">
              <Assignee i={i} />
            </span>
          )}
        </Row>
      </dl>
      {i.hint && <FixCard hint={hintOf(i.hint)} at={i.lastIn ? { deployment: i.lastIn.id } : undefined} />}
      {i.latest?.mixed && <Mixed />}
      {i.latest ? (
        <Trace
          projectId={ui.projectId}
          trace={i.trace}
          text={i.latest.text}
          report={report}
          onMaps={
            maps &&
            (() => {
              onLeave();
              ops.showMaps(ui.projectId, i, maps.id);
            })
          }
        />
      ) : (
        <Note>The text of its occurrences is not kept any more. They are still counted.</Note>
      )}
      {report && <Before report={report} at={i.latest!.at} />}
      {report && <Tags report={report} projectId={ui.projectId} />}
      <Chart chart={i.chart} deployments={i.deployments} />
      <Occurrences i={i} projectId={ui.projectId} now={now} onLeave={onLeave} />
    </div>
  );
}

const Row = ({ k, children }: { k: string; children: ReactNode }) => (
  <>
    <dt className="text-fg-subtle">{k}</dt>
    <dd className="min-w-0 text-fg">{children}</dd>
  </>
);

const Assignee = ({ i }: { i: IssueView }) => (
  <>
    {i.assignee ? <Who person={i.assignee} size={16} /> : <UserRound size={14} aria-hidden />}
    <span className="max-w-56 truncate">{i.assignee?.name ?? "Nobody"}</span>
  </>
);

const Seen = ({ iso, now, title, dep }: { iso: string; now: number; title: string; dep: IssueView["firstIn"] }) => (
  <span className="flex min-w-0 items-baseline gap-1.5">
    <span className="shrink-0" title={title}>
      {ago(iso, now)}
    </span>
    {dep && (
      <>
        <span className="shrink-0 text-fg-subtle">in</span>
        <Sha d={dep} className="text-fg-muted" />
      </>
    )}
  </span>
);

const Mixed = () => (
  <Note>
    Two errors were printed at the same time here, so their lines ended up between one another. Kild does not use such a trace to tell errors apart. A logger that writes one line of JSON per error avoids it.
  </Note>
);

function Occurrences({ i, projectId, now, onLeave }: { i: IssueView; projectId: string; now: number; onLeave(): void }) {
  const q = useIssueEvents(projectId, i.id);
  const list = q.data?.pages.flatMap((p) => p.items);
  return (
    <section aria-label="Last occurrences" className="flex flex-col gap-2">
      <h3 className="text-xs font-medium text-fg-muted">Last occurrences</h3>
      {q.isError && !list ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : !list ? (
        <div className="flex flex-col gap-1" aria-busy>
          {[0, 1, 2].map((k) => (
            <Skeleton key={k} className="h-8" />
          ))}
        </div>
      ) : list.length ? (
        <ol className="overflow-hidden rounded-md shadow-[0_0_0_1px_var(--color-line)]">
          {list.map((e) => (
            <Occurrence key={e.id} e={e} i={i} projectId={projectId} now={now} onLeave={onLeave} />
          ))}
        </ol>
      ) : (
        <p className="text-xs text-fg-subtle">The text of its occurrences is not kept any more.</p>
      )}
      {list && !!list.length && (
        <div className="flex min-h-6 items-center justify-between gap-3 text-2xs text-fg-subtle">
          <span>
            {full(list.length)} of {full(i.count)}
            {list.length < i.count && (
              <>
                . <SettingText text="Older ones keep only their count: issues.events.keep." scope={`project:${projectId}`} />
              </>
            )}
          </span>
          {q.hasNextPage && (
            <Button size="xs" variant="ghost" onClick={() => q.fetchNextPage()}>
              {q.isFetchNextPageError ? "Couldn't load them. Try again" : "Show older"}
            </Button>
          )}
        </div>
      )}
    </section>
  );
}

function Occurrence({ e, i, projectId, now, onLeave }: { e: IssueEvent; i: IssueView; projectId: string; now: number; onLeave(): void }) {
  const [open, setOpen] = useState(false);
  const spring = useSpring("snappy");
  const no = noLogs(e);
  const visitor = e.report && [visitorOf(e.report), e.report.page].filter(Boolean).join(" · ");
  return (
    <li className="border-line not-first:border-t">
      <div className="flex h-8 items-center gap-2 pr-1 text-xs">
        <button type="button" aria-expanded={open} onClick={() => setOpen(!open)} className="flex h-full min-w-0 flex-1 items-center gap-2 pl-2 text-left outline-none transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:bg-tint/[0.04] k-ring">
          <motion.span animate={{ rotate: open ? 90 : 0 }} transition={spring} className="inline-flex shrink-0 text-fg-subtle">
            <ChevronRight size={12} aria-hidden />
          </motion.span>
          <span className="tabular shrink-0 text-fg" title={ago(e.at, now)}>
            {new Date(e.at).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" })}
          </span>
          {e.deployment && <Sha d={e.deployment} className="shrink-0 text-2xs text-fg-subtle max-sm:hidden" />}
          {e.replica && (
            <span className="min-w-0 truncate text-2xs text-fg-subtle" title={e.replica}>
              {e.replica}
            </span>
          )}
          {visitor && (
            <span className="min-w-0 truncate text-2xs text-fg-subtle" title={visitor}>
              {visitor}
            </span>
          )}
          {e.mixed && <Chip>Mixed</Chip>}
        </button>
        {/* Kild does not keep what an SDK traces. */}
        {e.traceId && e.stream !== "sdk" && (
          <Tip content="The request it happened in">
            <Link to="/p/$projectId/traces/$traceId" params={{ projectId, traceId: e.traceId }} className="inline-flex h-6 shrink-0 items-center gap-1 rounded-xs px-1.5 text-accent outline-none transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:bg-tint/[0.05] k-ring">
              <Waypoints size={12} aria-hidden /> Trace
            </Link>
          </Tip>
        )}
        <Tip content={no || "Show in logs"}>
          <span className="inline-flex">
            <Button
              aria-label="Show in logs"
              variant="ghost"
              size="icon-sm"
              className="size-6"
              icon={ScrollText}
              disabled={!!no}
              onClick={() => {
                onLeave();
                ops.showInLogs(projectId, i, e);
              }}
            />
          </span>
        </Tip>
      </div>
      <Fold open={open}>
        <div className={cn("flex flex-col gap-2 p-2", !e.report && "pt-0")}>
          {e.mixed && <Mixed />}
          {e.report ? (
            <>
              <Trace projectId={projectId} trace={e.report.trace} text={e.text} report={e.report} />
              <Before report={e.report} at={e.at} />
              <Tags report={e.report} projectId={projectId} />
            </>
          ) : (
            <Printed text={e.text} className="max-h-72" />
          )}
        </div>
      </Fold>
    </li>
  );
}
