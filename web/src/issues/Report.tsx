// What an SDK sent with an error: who saw it, what they did just before, and
// its tags. All of it is a stranger's text, so it is shown as text and never as
// a link.
//
// The last steps first and the rest behind "Show all", without a scroll box of
// their own: Sentry went that way in 2024
// (https://sentry.io/changelog/improved-breadcrumbs-on-issues/).
import { ArrowRightLeft, Circle, Database, MousePointerClick, Route, TerminalSquare, TriangleAlert, type LucideIcon } from "lucide-react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Disclosure } from "@/ui/disclosure";
import { copy } from "./ops";
import { crumbBad, crumbBefore, crumbKind, crumbText, type CrumbKind } from "./sdk";
import { Fold } from "./Trace";
import type { IssueBreadcrumb, IssueReport } from "./types";

const ICON: Record<CrumbKind, LucideIcon> = { click: MousePointerClick, page: Route, request: ArrowRightLeft, log: TerminalSquare, query: Database, error: TriangleAlert, other: Circle };
const SAID: Record<CrumbKind, string> = { click: "Click", page: "Page", request: "Request", log: "Log", query: "Query", error: "Error", other: "Step" };

/** The newest first: what happened last explains most. */
export function Before({ report, at }: { report: IssueReport; at: string }) {
  const most = useSetting("ui.issues.crumbs");
  const [all, setAll] = useState(false);
  const list = [...report.breadcrumbs].reverse();
  if (!list.length) return null;
  const more = list.slice(most);
  return (
    <section aria-label="What happened before" className="flex flex-col gap-2">
      <h3 className="text-xs font-medium text-fg-muted">What happened before</h3>
      <div className="rounded-md py-1 shadow-[0_0_0_1px_var(--color-line)]">
        <ol>
          {list.slice(0, most).map((b, k) => (
            // oxlint-disable-next-line react/no-array-index-key -- the order is the identity
            <Crumb key={k} b={b} at={at} />
          ))}
        </ol>
        <Fold open={all}>
          <ol>
            {more.map((b, k) => (
              // oxlint-disable-next-line react/no-array-index-key -- the order is the identity
              <Crumb key={k} b={b} at={at} />
            ))}
          </ol>
        </Fold>
        {!!more.length && (
          <Button size="xs" variant="ghost" className="mx-1" aria-expanded={all} onClick={() => setAll(!all)}>
            {all ? "Show fewer" : `Show all ${list.length}`}
          </Button>
        )}
      </div>
    </section>
  );
}

function Crumb({ b, at }: { b: IssueBreadcrumb; at: string }) {
  const kind = crumbKind(b);
  const Icon = ICON[kind];
  const bad = crumbBad(b);
  const text = crumbText(b);
  const before = crumbBefore(b, at);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: the text can be selected and copied
    <li className="relative flex items-start gap-2 px-2.5 py-1 text-xs leading-4" onContextMenu={(e) => openContextMenu(e, [{ kind: "item", label: "Copy", onSelect: () => void copy(text, "it") }])}>
      <span className="sr-only">{SAID[kind]}</span>
      <Icon size={13} aria-hidden className={cn("mt-[1.5px] shrink-0", bad ? "text-crashed" : "text-fg-subtle")} />
      <span className={cn("line-clamp-3 min-w-0 flex-1 select-text wrap-anywhere", kind !== "click" && kind !== "error" && "font-mono text-2xs leading-4", bad ? "text-fg" : "text-fg-muted")} title={b.category}>
        {text}
      </span>
      {b.status && <span className={cn("tabular shrink-0 font-mono text-2xs leading-4", bad ? "text-crashed" : "text-fg-subtle")}>{b.status}</span>}
      <span className="tabular w-14 shrink-0 text-right text-2xs leading-4 text-fg-subtle" title={b.at && new Date(b.at).toLocaleString()}>
        {before && `−${before}`}
      </span>
    </li>
  );
}

/** Everything else it said about itself, folded. */
export function Tags({ report: r, projectId }: { report: IssueReport; projectId: string }) {
  const list = [...r.tags, ...([["environment", r.environment], ["level", r.level], ["sdk", r.sdk]] as const).flatMap(([key, value]) => (value ? [{ key, value }] : []))];
  const cut = r.cut && (
    <p className="text-2xs leading-4 text-fg-subtle">
      <SettingText text="Some of it was left out: it was more than issues.sdk.details.max_bytes." scope={`project:${projectId}`} />
    </p>
  );
  if (!list.length) return cut || null;
  return (
    <>
    <Disclosure label={`${list.length} ${list.length === 1 ? "tag" : "tags"}`}>
      <dl className="grid grid-cols-[minmax(0,auto)_minmax(0,1fr)] gap-x-4 gap-y-1 text-2xs leading-4">
        {list.map((t, k) => (
          // oxlint-disable-next-line react/no-array-index-key -- a key may come twice
          <div key={k} className="contents" onContextMenu={(e) => openContextMenu(e, [{ kind: "item", label: "Copy value", onSelect: () => void copy(t.value, "the value") }])}>
            <dt className="max-w-40 truncate text-fg-subtle" title={t.key}>
              {t.key}
            </dt>
            <dd className="min-w-0 font-mono text-fg-muted select-text wrap-anywhere">{t.value}</dd>
          </div>
        ))}
      </dl>
    </Disclosure>
    {cut}
    </>
  );
}
