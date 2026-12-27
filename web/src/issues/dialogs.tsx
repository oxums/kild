// What the menus of errors need from a screen: who is there, and the two
// questions a menu entry can not ask by itself (ignore for how long, merge
// with which others).
import { useQuery } from "@tanstack/react-query";
import { useRef, useState, type ReactNode } from "react";
import { sessionQuery } from "@/api/queries";
import { Problem } from "@/data/parts";
import { Checkbox } from "@/envs/parts";
import { useMembers } from "@/team/queries";
import { useDebounced } from "@/templates/queries";
import { useOpenKey } from "@/traces/parts";
import { silencePresets } from "@/monitors/queries";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Input, SearchInput } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { issuesApi } from "./api";
import { compact, errors, MAX_COUNT, MAX_QUERY, nameOf, placeOf, STATUS_LABEL, titleOf } from "./logic";
import { countsOf, type IssueUi } from "./menus";
import { ik } from "./queries";
import * as ops from "./ops";
import type { IssueView } from "./types";

/** ui for the menus, and the dialogs to draw. keys: the screen has the list's keys. */
export function useIssueUi(projectId: string, keys = false): { ui: IssueUi; dialogs: ReactNode } {
  const user = useQuery(sessionQuery).data?.user;
  const members = useMembers("project", projectId).data ?? [];
  const [ignoring, setIgnoring] = useState<IssueView[] | null>(null);
  const [merging, setMerging] = useState<IssueView | null>(null);
  const person = (id: string, name: string, email: string, avatarUrl?: string) => ({ id, name: name || email, avatarUrl });
  const ui: IssueUi = {
    projectId,
    keys,
    me: user && person(user.id, user.name, user.email, user.avatarUrl),
    // Somebody may be a member of the workspace and of the project.
    people: [...new Map(members.filter((m) => !m.disabled).map((m) => [m.userId, person(m.userId, m.name, m.email, m.avatarUrl)])).values()],
    waits: silencePresets(useSetting("ui.monitors.silence_presets")),
    counts: countsOf(useSetting("ui.issues.ignore_counts")),
    askIgnore: setIgnoring,
    askMerge: setMerging,
  };
  return {
    ui,
    dialogs: (
      <>
        <IgnoreDialog key={`i${useOpenKey(!!ignoring)}`} projectId={projectId} list={ignoring} onClose={() => setIgnoring(null)} />
        <MergeDialog key={`m${useOpenKey(!!merging)}`} projectId={projectId} into={merging} onClose={() => setMerging(null)} />
      </>
    ),
  };
}

/** For a datetime-local field: the time as this browser's clock says it. */
const local = (t: number) => new Date(t - new Date(t).getTimezoneOffset() * 60_000).toISOString().slice(0, 16);

function IgnoreDialog({ projectId, list, onClose }: { projectId: string; list: IssueView[] | null; onClose(): void }) {
  // What was shown stays while it closes.
  const [shown] = useState(list);
  const [opened] = useState(() => Date.now());
  const [how, setHow] = useState<"time" | "count">("time");
  const [until, setUntil] = useState(() => local(opened + 24 * 3600_000));
  const [count, setCount] = useState("10");
  const input = useRef<HTMLInputElement>(null);
  const at = Date.parse(until);
  const n = Number(count);
  const bad = how === "time" ? (Number.isFinite(at) && at > opened ? "" : "Pick a time in the future.") : Number.isInteger(n) && n > 0 && n <= MAX_COUNT ? "" : "Give a whole number above 0.";
  const l = list ?? shown;
  const go = async () => {
    if (!l || bad) return;
    if (await ops.ignore(projectId, l, how === "time" ? { until: at } : { count: n })) onClose();
  };
  return (
    <Dialog
      open={!!list}
      onOpenChange={(o) => !o && onClose()}
      title={l ? `Ignore ${l.length === 1 ? `“${nameOf(l[0]!)}”` : errors(l.length)}` : ""}
      description="It leaves the list of open errors, and is counted all the same."
      size="sm"
      initialFocus={input}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" disabled={!!bad} onClick={go}>
            Ignore
          </Button>
        </>
      }
    >
      <div className="flex flex-col items-start gap-3">
        <Segmented
          size="sm"
          aria-label="Until"
          value={how}
          onChange={setHow}
          items={[
            { value: "time", label: "Until a time" },
            { value: "count", label: "Until it happens more often" },
          ]}
        />
        {how === "time" ? (
          <Input ref={input} type="datetime-local" aria-label="Ignore until" value={until} onChange={(e) => setUntil(e.target.value)} onKeyDown={(e) => e.key === "Enter" && void go()} />
        ) : (
          // oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the input is inside
          <label className="flex items-center gap-2 text-fg-muted">
            <Input inputMode="numeric" aria-label="How many times more" value={count} onChange={(e) => setCount(e.target.value.replace(/\D/g, ""))} onKeyDown={(e) => e.key === "Enter" && void go()} className="w-28 tabular" />
            times more
          </label>
        )}
      </div>
      <p className="mt-1.5 h-4 text-2xs text-danger">{bad}</p>
    </Dialog>
  );
}

function MergeDialog({ projectId, into, onClose }: { projectId: string; into: IssueView | null; onClose(): void }) {
  const [shown] = useState(into);
  const [q, setQ] = useState("");
  const term = useDebounced(q.trim(), useSetting("ui.logs.search_debounce"));
  const [picked, setPicked] = useState<Map<string, IssueView>>(new Map());
  const search = useRef<HTMLInputElement>(null);
  const i = into ?? shown;
  const query = { status: "all" as const, service: i?.serviceId, q: term || undefined };
  const res = useQuery({ queryKey: [...ik.all(projectId), "merge", query], queryFn: () => issuesApi.list(projectId, query), enabled: !!into, placeholderData: (before) => before });
  if (!i) return null;
  const items = res.data?.items.filter((x) => x.id !== i.id && !x.other);
  return (
    <Dialog
      open={!!into}
      onOpenChange={(o) => !o && onClose()}
      title={`Merge into “${nameOf(i)}”`}
      description={`Pick the errors of ${i.serviceName} that are the same one.`}
      initialFocus={search}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" disabled={!picked.size} onClick={() => ops.merge(projectId, [i, ...picked.values()], i).then((ok) => ok && onClose())}>
            Merge…
          </Button>
        </>
      }
    >
      <SearchInput ref={search} value={q} onChange={setQ} maxLength={MAX_QUERY} placeholder="Search type, message or place" aria-label="Search errors" />
      <div className="mt-2 h-64 overflow-y-auto rounded-md p-1 shadow-[0_0_0_1px_var(--color-line)]">
        {res.isError && !items ? (
          <Problem error={res.error} onRetry={() => res.refetch()} />
        ) : !items ? (
          [0, 1, 2, 3].map((k) => <Skeleton key={k} className="m-1 h-10" />)
        ) : items.length ? (
          items.map((x) => (
            <label key={x.id} className="flex cursor-pointer items-center gap-2.5 rounded-sm px-2 py-1.5 transition-colors duration-[calc(120ms*var(--k-dur,1))] hover:bg-tint/[0.05]">
              <Checkbox
                checked={picked.has(x.id)}
                label={titleOf(x)}
                onChange={(on) =>
                  setPicked((m) => {
                    const next = new Map(m);
                    if (on) next.set(x.id, x);
                    else next.delete(x.id);
                    return next;
                  })
                }
              />
              <span className="min-w-0 flex-1">
                <span className="block truncate text-[13px] text-fg" title={`${titleOf(x)}: ${x.message}`}>
                  {titleOf(x)}
                  {x.type && <span className="text-fg-muted"> {x.message}</span>}
                </span>
                <span className="block truncate text-2xs text-fg-subtle" title={placeOf(x)}>
                  {STATUS_LABEL[x.status]}
                  {placeOf(x) && ` · ${placeOf(x)}`}
                </span>
              </span>
              <span className="tabular shrink-0 text-xs text-fg-muted">{compact(x.count)}</span>
            </label>
          ))
        ) : (
          <p className="px-6 py-10 text-center text-xs text-fg-subtle">{term ? "No other error of this service matches." : "This service has no other error."}</p>
        )}
      </div>
    </Dialog>
  );
}
