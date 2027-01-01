// The past of an environment (Google Docs and Figma version history, Git revert,
// Apple's Time Machine): the band of its points in time, the changes of its
// settings, and what is chosen on one of them. A revision shows what changed
// since and brings its settings back as a normal draft: history is never
// rewritten. A moment shows what going back to it would do, settings and data,
// before anything happens; a run shows itself. Every way starts here, and in the
// menus of the band, of a revision and of a point.
import { useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowLeftRight, ChevronLeft, Clock3, Copy, Pin, RotateCcw, SkipBack, TriangleAlert } from "lucide-react";
import { useRef, useState, type ReactNode } from "react";
import { envQuery, qk, useProjects } from "@/api/queries";
import { hereMention, mentionItem } from "@/assistant/mention-menu";
import { problemOf } from "@/backups/logic";
import { stamp } from "@/backups/pitr/time";
import { localZone } from "@/gates/time";
import { bytes } from "@/lib/format";
import { copy, errorText } from "@/panel/ops";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button, useBusy } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Sheet } from "@/ui/dialog";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { ErrorNote } from "../parts";
import { openReview } from "../review";
import type { Ask, Plan, Point, Run, State, What } from "../travel/api";
import { BackDialog, CopyDialog, NameDialog, UndoDialog } from "../travel/dialogs";
import { beforeOf, deniedOf, happened, lacks, lastDown, lastOfThose, noticesOf, openRun, pointBytes, pointName, runLine, runWord, withData, type Denied } from "../travel/logic";
import { momentMenu, takeHourly, takePoint, type Go } from "../travel/ops";
import { PlanView, WhichOne, Why, WhyLine } from "../travel/PlanView";
import { tk, useDeleted, useDeployed, usePlan, useRun, useRuns, useServerTime, useTravel } from "../travel/queries";
import { RunActions, RunView } from "../travel/RunView";
import { ScheduleDialog } from "../travel/ScheduleDialog";
import { TravelBand } from "../travel/TravelBand";
import { lifeApi, lifeKeys, type HistoryEntry } from "./api";
import { Pill, Unread, useDialog } from "./parts";
import { RevisionView, type Tab } from "./RevisionView";
import type { LifeUi } from "./store";
import { Timeline } from "./Timeline";

type Chosen = { kind: "revision"; n: number } | { kind: "moment"; at: number; point?: string } | { kind: "wall"; wall: string } | { kind: "run"; id: string };
type Way = "copy" | "back";
type Asking = { kind: Way; plan: Plan; ask: Ask } | { kind: "undo"; run: Run } | { kind: "schedule" } | { kind: "name"; point: Point };

const ms = (iso: string) => Date.parse(iso);

export function HistorySheet({ envId, start, open, onClose }: { envId: string; start: NonNullable<LifeUi["history"]>; open: boolean; onClose: () => void }) {
  const { data: projects } = useProjects();
  const env = projects?.environments.find((e) => e.id === envId);
  const name = env?.name ?? "environment";
  const resources = useQuery(envQuery(envId)).data?.resources;
  const qc = useQueryClient();
  const tz = localZone();
  const now = useServerTime();

  const list = useInfiniteQuery({
    queryKey: lifeKeys.history(envId),
    queryFn: ({ pageParam }) => lifeApi.history(envId, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (p) => p.next || undefined,
    enabled: open,
  });
  const items = list.data?.pages.flatMap((p) => p.items) ?? [];
  const travel = useTravel(envId, open);
  const runs = useRuns(envId, open);
  const deployed = useDeployed(envId, open);
  const points = travel.data?.points ?? [];
  const past = happened(items, deployed.data ?? [], points, (id) => resources?.find((r) => r.id === id)?.name);
  const no = deniedOf(travel.data, env?.protected);

  const [side, setSide] = useState<"settings" | "points">(start.list ?? "settings");
  const [picked, setPicked] = useState<Chosen | null>(() =>
    start.run ? { kind: "run", id: start.run } : start.at !== undefined ? { kind: "moment", at: start.at, point: start.point } : start.revision ? { kind: "revision", n: start.revision } : null,
  );
  // On a phone: the list, or what was chosen in it.
  const [detail, setDetail] = useState(picked !== null);
  const [what, setWhat] = useState<What>("everything");
  // Asked for in a menu before its plan was there.
  const [then, setThen] = useState<Way | null>(null);
  const [stale, setStale] = useState(false);
  const [tab, setTab] = useState<Tab>("changes");
  const [against, setAgainst] = useState("head");
  const [error, setError] = useState<string | null>(null);
  const dialog = useDialog<Asking>();
  const rows = useRef<HTMLDivElement>(null);
  const pane = useRef<HTMLDivElement>(null);

  // Until something is chosen: what goes on now, which stays in view when it ends, else the settings before the last change.
  const going = runs.data?.find(openRun);
  if (!picked && going) setPicked({ kind: "run", id: going.id });
  const before = items.find((i) => !i.head)?.number ?? items[0]?.number;
  const chosen: Chosen | null = picked ?? (runs.isPending || going || !before ? null : { kind: "revision", n: before });
  const revision = chosen?.kind === "revision" ? items.find((i) => i.number === chosen.n) : undefined;
  const point = chosen?.kind === "moment" ? points.find((p) => p.id === chosen.point) : undefined;
  const read = useRun(chosen?.kind === "run" ? chosen.id : undefined).data?.run; // a notification can open one that no list has any more
  const run = chosen?.kind === "run" ? (read ?? runs.data?.find((r) => r.id === chosen.id)) : undefined;

  const choose = (c: Chosen, next: Way | null = null) => {
    setPicked(c);
    setThen(next);
    setStale(false);
    setError(null);
    setDetail(true);
  };
  const go: Go = (m, next) => {
    if (next === "copy") setWhat("everything"); // nothing less can be one
    choose({ kind: "moment", at: m.at, point: m.point ?? points.find((p) => ms(p.at) === m.at)?.id }, next);
  };
  const schedule = () => dialog.show({ kind: "schedule" });

  const ask: Ask | null = open && chosen?.kind === "moment" ? { ...(point ? { point: point.id } : { at: new Date(chosen.at).toISOString() }), what } : null;
  const plan = usePlan(envId, ask);
  const fresh = plan.isPlaceholderData || plan.isFetching || plan.isError ? undefined : plan.data;
  if (then && (fresh || plan.isError)) {
    setThen(null);
    if (ask && fresh?.[then].ok) dialog.show({ kind: then, plan: fresh, ask });
  }
  const asked = dialog.about;
  const started = (r: Run) => {
    dialog.close();
    choose({ kind: "run", id: r.id });
  };
  const changed = () => {
    dialog.close();
    setStale(true);
    void qc.invalidateQueries({ queryKey: tk.plans(envId) });
  };
  if (start.ask && !asked && (start.ask === "undo" ? run : travel.data)) dialog.show(start.ask === "undo" ? { kind: "undo", run: run! } : { kind: "schedule" });

  const restoring = useBusy(); // the requests, not the question between them
  const restore = async (n: number) => {
    setError(null);
    try {
      const p = await restoring.track(qc.fetchQuery({ queryKey: lifeKeys.restorePlan(envId, n), queryFn: () => lifeApi.restorePlan(envId, n), staleTime: 0 }));
      if (!p.diff.resources.length && !(p.diff.fields ?? []).length) {
        toast({ title: `Already as revision ${n}`, description: "Your draft (or the live configuration) matches it.", tone: "info" });
        return;
      }
      const ok = await confirm({
        title: `Restore the settings of “${name}” to revision ${n}?`,
        body: (
          <div className="flex flex-col gap-2 text-pretty">
            <p>
              {p.diff.resources.length} resource{p.diff.resources.length === 1 ? "" : "s"} change in your draft. Nothing runs until you review and deploy it.{!p.swapped.length && !p.empty.length && " Data is not rolled back."}
            </p>
            {p.swapped.length > 0 && <p className="text-warning">Get another volume, with its data: {p.swapped.join(", ")}.</p>}
            {p.removes.length > 0 && (
              <p className="text-danger">
                Removed on deploy, with their data: <span className="font-medium">{p.removes.join(", ")}</span>.
              </p>
            )}
            {p.empty.length > 0 && <p className="text-fg-muted">Come back, maybe without their old data: {p.empty.join(", ")}.</p>}
          </div>
        ),
        confirmLabel: "Stage restore",
        danger: p.removes.length > 0,
        typeToConfirm: p.removes.length > 0 ? name : undefined,
      });
      if (!ok) return;
      await restoring.track(lifeApi.restore(envId, n, p.removes.length > 0 ? name : undefined));
      await qc.invalidateQueries({ queryKey: qk.env(envId) });
      toast({ title: `Staged a restore to revision ${n}`, description: "It's in your draft. Review it, then deploy.", tone: "success", action: { label: "Review", onClick: () => openReview(envId) } });
      onClose();
    } catch (e) {
      setError(errorText(e));
    }
  };

  /** The last moment it was as this revision left it, with all that was written until then; null: it still is; undefined: not known yet. */
  const lastMoment = (it: HistoryEntry) => {
    const next = items.find((i) => i.number === it.number + 1);
    return deployed.isPending ? undefined : lastOfThose(past, it.number, ms(it.createdAt), next && ms(next.createdAt));
  };
  const here = revision && lastMoment(revision);
  const compare = (n: number, to: string) => {
    choose({ kind: "revision", n });
    setAgainst(to);
    setTab("changes");
  };
  const revisionMenu = (n: number): MenuEntry[] => {
    const it = items.find((i) => i.number === n)!;
    const at = lastMoment(it);
    return [
      { kind: "item", label: "Restore settings…", icon: RotateCcw, disabled: no.edit || (it.head && LIVE), onSelect: () => void restore(n) },
      { kind: "item", label: "Go back here, data too…", icon: Clock3, disabled: no.back || (at === null && IS_NOW) || (!at && "Loading"), onSelect: () => go({ at: at! }) },
      { kind: "item", label: "Go back to right before it…", icon: SkipBack, disabled: no.back || (n <= 1 && "There was nothing before it"), onSelect: () => go({ at: beforeOf(past, ms(it.createdAt)) }) },
      { kind: "separator" },
      { kind: "item", label: "Compare with now", icon: ArrowLeftRight, disabled: it.head && IS_NOW, onSelect: () => compare(n, "head") },
      { kind: "item", label: "Compare with the revision before", icon: ArrowLeftRight, disabled: n <= 1 ? "The first revision" : false, onSelect: () => compare(n, String(n - 1)) },
      { kind: "separator" },
      { kind: "item", label: `Copy revision number (r${n})`, icon: Copy, onSelect: () => void copy(String(n), "revision number") },
      mentionItem(hereMention(envId)),
    ];
  };
  const pointMenu = (at: number | null, p: Point | undefined) => momentMenu(envId, at, p, no, { go, name: (x) => dialog.show({ kind: "name", point: x }), schedule });

  const taken = projects?.environments.filter((e) => e.projectId === env?.projectId).map((e) => e.name) ?? [];
  const down = lastDown(runs.data ?? []);
  // What to tell, first what is not shown already.
  const deleted = useDeleted();
  const told = noticesOf(runs.data?.filter((r) => !deleted(r)), now, useSetting("ui.travel.news_for"));
  const notice = told.find((r) => r.id !== run?.id);
  const inList = notice ?? told[0];
  const goes = (r: Run) => openRun(r) && r.state !== "ready"; // that one waits for a person
  const made = env?.createdAt ? ms(env.createdAt) : null;

  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      className="w-[min(860px,calc(100vw-16px))]"
      title={`History of “${name}”`}
      initialFocus={detail ? pane : rows}
      footer={
        <>
          <span className="h-8" />
          {notice && (
            <Button variant="ghost" size="sm" className="mr-auto -ml-2 min-w-0 shrink max-sm:hidden [&>span]:min-w-0" onClick={() => choose({ kind: "run", id: notice.id })}>
              {goes(notice) ? <SpinnerClassic size={14} /> : <RotateCcw aria-hidden />}
              <span className="truncate tabular">{runLine(notice, tz, now)}</span>
            </Button>
          )}
          {/* On a phone the list doesn't say whose buttons these are. */}
          <span className={detail ? "contents" : "contents max-sm:hidden"}>
            {chosen?.kind === "revision" && (
              <>
                <WhyLine no={no.undo || no.edit} rest={(here === null && IS_NOW) || no.back} />
                <Why no={no.back || (here === null && IS_NOW)} say={here ? `As of ${stamp(here, tz, now)}, right before the next change` : undefined}>
                  <Button variant="outline" disabled={!here || !!no.back} onClick={() => go({ at: here! })}>
                    Go back here, data too…
                  </Button>
                </Why>
                <Why no={no.edit || (revision?.head && LIVE)}>
                  <Button variant="primary" disabled={!revision || revision.head || !!no.edit} pending={restoring.spinning} onClick={() => void restore(chosen.n)}>
                    Restore settings…
                  </Button>
                </Why>
              </>
            )}
            {ask && !plan.isError && <Ways plan={plan.data} fresh={!!fresh} what={what} no={no} onAsk={(kind) => fresh && dialog.show({ kind, plan: fresh, ask })} />}
            {run && <RunActions run={run} runs={runs.data ?? []} envName={name} here={(id) => !resources || resources.some((r) => r.id === id)} downMs={down} undoMs={travel.data?.schedule.undoKeepMs} no={no.undo} go={go} onClose={onClose} onUndo={() => dialog.show({ kind: "undo", run })} />}
          </span>
        </>
      }
    >
      <div className="flex h-full min-h-0 flex-col gap-3">
        <TravelBand
          envId={envId}
          made={made}
          state={travel.data}
          past={past}
          unread={deployed.isPending ? "Loading" : deployed.isError ? "The deployments could not be read. Open this page again." : ""}
          at={picked && chosen ? (chosen.kind === "moment" ? chosen.at : revision ? (here ?? null) : run ? ms(run.at) : null) : null}
          noTake={no.take}
          onPick={go}
          onQuestion={(wall) => choose({ kind: "wall", wall })}
          onOpen={() => setDetail(true)}
          onSchedule={schedule}
          menu={pointMenu}
          cover={coverOf(envId, travel, made, no, schedule, () => {
            setSide("points");
            setDetail(false);
          })}
        />
        <div className="grid min-h-72 flex-1 grid-cols-[240px_minmax(0,1fr)] grid-rows-[minmax(0,1fr)] gap-4 max-sm:grid-cols-1">
          <div className={detail ? "flex min-h-0 flex-col gap-2 max-sm:hidden" : "flex min-h-0 flex-col gap-2"}>
            <div className="flex items-center justify-between">
              <Segmented
                size="sm"
                aria-label="Show"
                value={side}
                onChange={setSide}
                items={[
                  { value: "settings", label: "Settings" },
                  { value: "points", label: "Points in time" },
                ]}
              />
              {/* On a phone the footer has no room for it beside the buttons. */}
              {inList && (
                <Button variant="ghost" size="xs" className="sm:hidden" onClick={() => choose({ kind: "run", id: inList.id })}>
                  {goes(inList) ? <SpinnerClassic size={12} /> : <RotateCcw aria-hidden />}
                  {inList.state !== "done" ? runWord(inList) : inList.mode === "copy" ? "Copy ready" : "Went back"}
                </Button>
              )}
            </div>
            {side === "settings" ? (
              <Timeline
                ref={rows}
                label="Revisions"
                loading={list.isLoading}
                empty={list.error ? <Unread error={list.error} again={() => list.refetch()} /> : <None>Nothing was applied yet.</None>}
                entries={items.map((it) => ({ key: String(it.number), at: it.createdAt, title: it.message || `Revision ${it.number}`, tag: `r${it.number}`, sub: it.author, dot: it.head ? "bg-live" : undefined, extra: it.head && <Pill tone="live">Now</Pill> }))}
                active={chosen?.kind === "revision" ? String(chosen.n) : undefined}
                onSelect={(k) => choose({ kind: "revision", n: Number(k) })}
                menu={(k) => revisionMenu(Number(k))}
                more={
                  list.hasNextPage && (
                    <Button size="xs" variant="ghost" className="m-2 self-start" onClick={() => list.fetchNextPage()}>
                      Older revisions
                    </Button>
                  )
                }
              />
            ) : (
              <Timeline
                ref={rows}
                label="Points in time"
                loading={travel.isLoading}
                empty={travel.error ? <Unread error={travel.error} again={() => travel.refetch()} /> : <None>None yet.</None>}
                entries={points
                  .filter((p) => p.state !== "deleting")
                  .map((p) => ({ key: p.id, at: p.at, title: p.state === "taking" ? "Being taken" : pointName(p), sub: pointBytes(p) > 0 ? bytes(pointBytes(p)) : undefined, extra: <Signs p={p} /> }))}
                active={point?.id}
                onSelect={(k) => go({ at: ms(points.find((p) => p.id === k)!.at), point: k })}
                menu={(k) => {
                  const p = points.find((x) => x.id === k)!;
                  return pointMenu(ms(p.at), p);
                }}
              />
            )}
          </div>
          <div ref={pane} tabIndex={-1} className={detail ? "flex min-h-0 min-w-0 flex-col gap-3 outline-none" : "flex min-h-0 min-w-0 flex-col gap-3 outline-none max-sm:hidden"}>
            <Button size="sm" variant="ghost" icon={ChevronLeft} className="-ml-2 self-start sm:hidden" onClick={() => setDetail(false)}>
              All
            </Button>
            {!chosen ? (
              <Skeleton className="h-14" />
            ) : chosen.kind === "revision" ? (
              <RevisionView envId={envId} selected={chosen.n} items={items} tab={tab} onTab={setTab} against={against} onAgainst={setAgainst} />
            ) : chosen.kind === "wall" ? (
              <WhichOne wall={chosen.wall} onPick={(at) => go({ at })} />
            ) : chosen.kind === "run" ? (
              <RunView id={chosen.id} runs={runs.data ?? []} onClose={onClose} />
            ) : (
              <PlanView
                envId={envId}
                at={chosen.at}
                point={point}
                plan={plan.data}
                loading={!fresh && !plan.isError}
                error={plan.error}
                onRetry={() => plan.refetch()}
                what={what}
                onWhat={(w) => {
                  setWhat(w);
                  setThen(null);
                }}
                go={go}
                menu={() => pointMenu(chosen.at, point)}
                noEdit={no.edit}
                notice={stale && <p className="k-rise rounded-md bg-accent/10 px-3 py-2 text-xs text-fg">Something changed since you looked. Read it again, then go on.</p>}
              />
            )}
            <ErrorNote text={error} />
          </div>
        </div>
      </div>
      {asked?.kind === "copy" && <CopyDialog key={asked.seq} envId={envId} envName={name} ask={asked.ask} plan={asked.plan} taken={taken} open={dialog.open} onClose={dialog.close} onStarted={started} onStale={changed} />}
      {asked?.kind === "back" && <BackDialog key={asked.seq} envId={envId} envName={name} ask={asked.ask} plan={asked.plan} downMs={down} open={dialog.open} onClose={dialog.close} onStarted={started} onStale={changed} />}
      {asked?.kind === "undo" && <UndoDialog key={asked.seq} run={asked.run} envName={name} no={no.undo} open={dialog.open} onClose={dialog.close} onStarted={started} />}
      {asked?.kind === "name" && <NameDialog key={asked.seq} point={asked.point} open={dialog.open} onClose={dialog.close} />}
      {asked?.kind === "schedule" && travel.data && <ScheduleDialog key={asked.seq} envId={envId} state={travel.data} no={no} open={dialog.open} onClose={dialog.close} />}
    </Sheet>
  );
}

const None = ({ children }: { children: ReactNode }) => <p className="py-6 text-center text-fg-muted">{children}</p>;
const IS_NOW = "This is now";
const LIVE = "These are the live settings";

/** Kept, or not complete. */
function Signs({ p }: { p: Point }) {
  if (p.state === "taking") return <SpinnerClassic size={12} />;
  const less = lacks(p);
  return (
    <>
      {p.kept && <Pin size={11} className="shrink-0 text-accent" aria-label="Kept" />}
      {less && (
        <Tip content={less}>
          <TriangleAlert size={11} className="shrink-0 text-warning" aria-label={less} />
        </Tip>
      )}
    </>
  );
}

/** The ways back from a moment. One that the plan rules out has no button: the card above says why. */
function Ways({ plan, fresh, what, no, onAsk }: { plan: Plan | undefined; fresh: boolean; what: What; no: Denied; onAsk(w: Way): void }) {
  const noCopy = no.copy || (what === "data" && "A copy always has everything");
  const [back, copy] = [!plan || plan.back.ok, !plan || plan.copy.ok || what === "data"];
  return (
    <>
      {(back || copy) && <WhyLine no={no.undo || (!no.back && no.copy)} rest={(back && no.back) || (copy && noCopy)} />}
      {back && (
        <Why no={no.back}>
          <Button variant="secondary" disabled={!fresh || !!no.back} onClick={() => onAsk("back")}>
            Go back here…
          </Button>
        </Why>
      )}
      {copy && (
        <Why no={noCopy}>
          <Button variant="primary" disabled={!fresh || !!noCopy} onClick={() => onAsk("copy")}>
            Open as a copy…
          </Button>
        </Why>
      )}
    </>
  );
}

/** What the band says instead of a time, in its place: it loads, can't be read, is off, or has nothing to go back to. */
function coverOf(envId: string, q: { data?: State; error: unknown }, made: number | null, no: Denied, onWhy: () => void, onError: () => void): ReactNode {
  const s = q.data;
  const line = (children: ReactNode) => <p className="k-rise flex min-w-0 items-center justify-center gap-2 px-2 text-xs text-fg-muted">{children}</p>;
  if (!s)
    return q.error ? (
      line(
        <>
          <span className="min-w-0 truncate">{problemOf(q.error).what}</span>
          <Button size="xs" onClick={onError}>
            Why?
          </Button>
        </>,
      )
    ) : (
      <Skeleton className="h-8 w-full" />
    );
  if (!s.enabled) return line(<SettingText text="Turned off: timetravel.enabled" />);
  const data = withData(s);
  if (data.length ? s.points.some((p) => p.state === "done") || data.some((a) => a.windows.length + a.backups.length) : made !== null) return undefined;
  if (!data.some((a) => a.points))
    return line(
      <>
        Its data can't go back yet
        <Button size="xs" onClick={onWhy}>
          Why?
        </Button>
      </>,
    );
  if (s.points.some((p) => p.state === "taking"))
    return line(
      <>
        <SpinnerClassic size={12} /> Taking the first point
      </>,
    );
  return line(
    <>
      No points yet
      {!no.take && (
        <>
          {!s.schedule.schedule && (
            <Button size="xs" variant="primary" onClick={() => takeHourly(envId)}>
              Every hour
            </Button>
          )}
          <Button size="xs" onClick={() => takePoint(envId)}>
            Just one now
          </Button>
        </>
      )}
    </>,
  );
}
