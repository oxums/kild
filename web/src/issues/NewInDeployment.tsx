// "New in this deployment" on the deployment page: the errors it brought, above
// its logs. The section is there from the first second of the build, and as high
// while it loads, with none and with many (the first one, the rest on a click),
// so the logs below never move by themselves.
import { Bug, ChevronDown, CircleCheck, Info } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { envQuery } from "@/api/queries";
import type { Deployment } from "@/api/types";
import { errText } from "@/traces/http";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { closeDeployment } from "@/panel/panel-store";
import { useNow } from "@/traces/parts";
import { Button } from "@/ui/button";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { useIssueUi } from "./dialogs";
import { IssueRow } from "./IssueRow";
import { IssueSheet } from "./IssueSheet";
import { full, nothingNew, since } from "./logic";
import { issueMenu } from "./menus";
import { openErrors, turnOn } from "./ops";
import { useSwitch } from "./parts";
import { useDeploymentIssues, useIssuesLive } from "./queries";
import type { DeploymentIssues, IssueView } from "./types";

/** Nothing of it runs yet, or ever will. */
const NOT_YET = new Set(["queued", "waiting", "building"]);
const NEVER = new Set(["cancelled", "skipped"]);

/** What the section and the badge beside the logs' tabs show. A failed one may have started and died of an error. */
export function useNewErrors(d: Deployment, runs: boolean) {
  const projectId = useQuery({ ...envQuery(d.environmentId), select: (v) => v.environment.projectId }).data;
  const shown = runs && !NEVER.has(d.state);
  const ask = shown && !NOT_YET.has(d.state);
  const q = useDeploymentIssues(projectId, d, ask);
  useIssuesLive(ask ? projectId : undefined);
  return { projectId, q, shown, ask, open: q.data?.items.filter((i) => i.status === "open").length ?? 0 };
}

/** How many open ones it brought, at the end of the logs' tabs: over their free space, so it moves none of them. */
export function NewBadge({ open }: { open: number }) {
  if (!open) return null;
  const said = `${full(open)} new ${open === 1 ? "error" : "errors"}`;
  return (
    <Tip content={said}>
      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- an icon and a number read as one phrase */}
      <span role="img" aria-label={said} className="k-rise tabular absolute top-1.5 right-0 inline-flex h-5 items-center gap-1 rounded-full bg-crashed/15 px-1.5 text-2xs font-medium text-crashed">
        <Bug size={12} aria-hidden /> {full(open)}
      </span>
    </Tip>
  );
}

export function NewInDeployment({ d, found }: { d: Deployment; found: ReturnType<typeof useNewErrors> }) {
  const { projectId, q, shown, ask } = found;
  const [all, setAll] = useState(false);
  const now = useNow();
  if (!shown) return null;
  const h = q.data;
  const count = h?.items.length ?? 0;
  return (
    <section aria-label="New in this deployment" className="@container flex flex-col gap-2">
      <div className="flex h-6 items-center justify-between gap-2">
        <h3 className="text-xs font-medium text-fg-muted">New in this deployment</h3>
        {count > 1 && (
          <Button size="xs" variant="ghost" aria-expanded={all} iconRight={ChevronDown} onClick={() => setAll(!all)}>
            {all ? "Show the first" : `Show all ${full(count)}`}
          </Button>
        )}
      </div>
      <div className="flex min-h-16 flex-col justify-center gap-2">
      {!ask ? (
        <None d={d} now={now} />
      ) : h && projectId ? (
        h.items.length ? (
          <Found projectId={projectId} h={h} now={now} all={all} />
        ) : h.enabled ? (
          <None d={d} now={now} h={h}>
            <Known h={h} projectId={projectId} d={d} />
          </None>
        ) : (
          <Off projectId={projectId} h={h} d={d} />
        )
      ) : q.isError ? (
        <p className="flex h-10 items-center gap-2 text-xs text-fg-muted">
          <span className="min-w-0 truncate" title={errText(q.error)}>
            {errText(q.error)}
          </span>
          <Button size="xs" variant="ghost" onClick={() => q.refetch()}>
            Try again
          </Button>
        </p>
      ) : (
        <Skeleton className="h-16" />
      )}
      </div>
    </section>
  );
}

function None({ d, now, h, children }: { d: Deployment; now: number; h?: DeploymentIssues; children?: ReactNode }) {
  // The server says when it was made for one that never went live.
  const { text, ok } = nothingNew(d.state, !!h && Date.parse(h.since) > Date.parse(d.createdAt), h ? since(h.since, now) : "");
  const Icon = ok ? CircleCheck : Info;
  return (
    <p className="flex min-h-10 items-center gap-2 text-xs text-fg-muted">
      <Icon size={14} aria-hidden className={cn("shrink-0", ok ? "text-live" : "text-fg-subtle")} />
      <span className="min-w-0">
        {text}
        {children}
      </span>
    </p>
  );
}

/** "3 known ones occurred again", which opens the list of all that occurred in it. */
function Known({ h, projectId, d }: { h: DeploymentIssues; projectId: string; d: Deployment }) {
  if (!h.known) return null;
  return (
    <>
      {" "}
      <button
        type="button"
        onClick={() => {
          closeDeployment();
          openErrors(projectId, { deployment: d.id });
        }}
        className="rounded-xs text-accent underline decoration-accent/40 underline-offset-2 outline-none transition-colors duration-150 hover:decoration-accent k-ring"
      >
        {full(h.known)} known {h.known === 1 ? "one" : "ones"} occurred again
      </button>
      {h.known === 1 ? ", be it open, resolved or ignored." : ", counting resolved and ignored ones."}
    </>
  );
}

function Off({ projectId, h, d }: { projectId: string; h: DeploymentIssues; d: Deployment }) {
  const s = useSwitch(projectId, h, { id: d.environmentId, name: "this environment" });
  return (
    <p className="flex min-h-10 items-center gap-2 text-xs text-fg-muted">
      <span className="min-w-0 flex-1" title={s.body}>
        {s.title}. {!s.button && s.ask}
      </span>
      {s.button && (
        <Button size="xs" onClick={() => turnOn(projectId, h.offBy, d.environmentId)}>
          Turn on
        </Button>
      )}
    </p>
  );
}

function Found({ projectId, h, now, all }: { projectId: string; h: DeploymentIssues; now: number; all: boolean }) {
  const { ui, dialogs } = useIssueUi(projectId);
  const [open, setOpen] = useState<string>();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const row = (i: IssueView) => <IssueRow key={i.id} i={i} now={now} place={false} status tab menu={() => issueMenu(i, ui, () => setOpen(i.id))} onOpen={() => setOpen(i.id)} />;
  const [first, ...rest] = h.items;
  return (
    <>
      <div
        // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- rich rows, not a native select
        role="listbox"
        tabIndex={-1}
        aria-label="New errors"
        className="rounded-lg p-1 shadow-[0_0_0_1px_var(--color-line)] outline-none"
        onKeyDown={(e) => {
          const el = e.target as HTMLElement;
          if ((e.key !== "Enter" && e.key !== " ") || el.role !== "option") return;
          e.preventDefault();
          el.click();
        }}
      >
        {row(first!)}
        <AnimatePresence initial={false}>
          {all && (
            <motion.div initial={{ height: reduce ? "auto" : 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: reduce ? "auto" : 0, opacity: 0 }} transition={spring} className="overflow-hidden">
              {rest.map(row)}
            </motion.div>
          )}
        </AnimatePresence>
      </div>
      <IssueSheet projectId={projectId} id={open} known={(id) => h.items.find((i) => i.id === id)} now={now} onClose={() => setOpen(undefined)} />
      {dialogs}
    </>
  );
}
