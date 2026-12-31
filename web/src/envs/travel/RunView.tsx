// A run while it goes on and after it: every copy, then every service, as steps
// instead of an estimate nobody could keep (nngroup.com/articles/
// designing-for-waits-and-interruptions). It goes on without this page.
import { CopyPlus, RotateCcw } from "lucide-react";
import { problemOf } from "@/backups/logic";
import { ProblemCard, Stepper } from "@/backups/parts";
import { shortStamp, stamp } from "@/backups/pitr/time";
import { localZone } from "@/gates/time";
import { SettingText } from "@/settings/SettingLink";
import { Button, useBusy } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Skeleton } from "@/ui/skeleton";
import { Pill, Unread } from "../life/parts";
import { travelApi, type Run } from "./api";
import { canUndo, downFor, lag, lost, names, openRun, removesText, runText, runWord, stepsOf, undoFirst } from "./logic";
import { act, openCopy, openLogs, stopRun, type Go } from "./ops";
import { Head, Why, WhyLine } from "./PlanView";
import { useDeleted, useRun, useServerTime } from "./queries";

const ms = (iso: string) => Date.parse(iso);

/** runs: those of its environment. */
export function RunView({ id, runs, onClose }: { id: string; runs: Run[]; onClose(): void }) {
  const q = useRun(id);
  const deleted = useDeleted();
  const tz = localZone();
  const now = useServerTime(1000);
  const r = q.data?.run;
  if (q.error && !r) return <Unread error={q.error} again={() => q.refetch()} />;
  if (!r) return <Skeleton className="h-13" />;
  const steps = stepsOf(r, tz, now);
  const down = downFor(r, now);
  const copy = r.mode === "copy";
  const stopped = down !== null && !r.downTo && openRun(r);
  const undo = canUndo(r, now);
  const first = undo && undoFirst(runs, r);
  const no = undo && !first && q.data?.since?.problem;
  const until = [
    r.state === "ready" && r.readyUntil && `It waits until ${shortStamp(ms(r.readyUntil), tz, now)}, and ends by itself then.`,
    deleted(r) && "It was deleted since.",
    first ? "It can be undone once the newer one is." : undo && !no && r.undoUntil && `It can be ${r.error ? "tried again" : "undone"} until ${shortStamp(ms(r.undoUntil), tz, now)}.`,
    !openRun(r) && r.keptUntil && ms(r.keptUntil) > now && `What was written in between stays in volumes beside the rest until ${shortStamp(ms(r.keptUntil), tz, now)}.`,
  ].filter(Boolean);
  const text = [runText(r), ...until].filter(Boolean).join(" ");
  const logs = (resourceId: string, deploymentId: string) => {
    onClose();
    openLogs(r, resourceId, deploymentId);
  };
  const bad = r.notStarted?.deploymentId ? r.notStarted : null;
  return (
    <>
      <Head icon={copy ? CopyPlus : RotateCcw} title={copy ? r.intoName : `Back to ${stamp(ms(r.at), tz, now)}`} more={<RunPill r={r} />}>
        {copy ? `as of ${stamp(ms(r.at), tz, now)}` : `${r.what === "data" ? "Only the data · " : ""}started ${shortStamp(ms(r.createdAt), tz, now)}`}
        {r.byName && ` by ${r.byName}`}
        {down !== null && ` · ${stopped ? "down for" : "was down for"} ${lag(down)}`}
      </Head>
      <div className="flex min-h-0 flex-1 flex-col gap-3 overflow-y-auto">
        {text && <p className="px-1 text-xs text-pretty text-fg-muted">{text}</p>}
        {r.error && (
          <ProblemCard
            problem={problemOf(r.error)}
            actions={
              bad && (
                <Button size="sm" onClick={() => logs(bad.resourceId, bad.deploymentId!)}>
                  Logs of {bad.name}
                </Button>
              )
            }
          />
        )}
        {no && no.why !== r.error?.why && <ProblemCard problem={problemOf(no)} />}
        {r.notes.map((n) => (
          <p key={n} className="rounded-md bg-warning/10 px-3 py-2 text-xs text-pretty text-fg">
            <SettingText text={n} />
          </p>
        ))}
        {steps.length > 0 && (
          <div className="px-1">
            <Stepper
              steps={steps}
              labels={{
                list: "What happens",
                steps: Object.fromEntries(
                  steps.map(({ name, label, failed: f }) => [
                    name,
                    f ? (
                      <>
                        {label}
                        <button
                          type="button"
                          className="-my-1 ml-1 px-1 py-1 text-xs text-fg-muted underline underline-offset-2 hover:text-fg"
                          aria-label={`Logs of ${label}`}
                          onClick={() => logs(f.resourceId, f.deploymentId)}
                        >
                          Logs
                        </button>
                      </>
                    ) : (
                      label
                    ),
                  ]),
                ),
              }}
            />
          </div>
        )}
      </div>
    </>
  );
}

function RunPill({ r }: { r: Run }) {
  const tone = openRun(r) ? "accent" : r.state === "failed" ? "danger" : r.state !== "done" ? undefined : r.services.some((s) => s.state === "failed") ? "warn" : "live";
  return <Pill tone={tone}>{runWord(r)}</Pill>;
}

/** What can be done with a run now, for the footer. runs: those of its environment. here: whether something is in it today. undoMs: how long an undo stays possible. no: why this person can't. */
export function RunActions({ run: r, runs, envName, here, downMs, undoMs, no, onUndo, go, onClose }: { run: Run; runs: Run[]; envName: string; here(id: string): boolean; downMs: number | null; undoMs: number | undefined; no: string | false; onUndo(): void; go: Go; onClose(): void }) {
  const now = useServerTime();
  const deleted = useDeleted();
  const tz = localZone();
  const [stopping, switching] = [useBusy(), useBusy()]; // the request, not the question before it
  const stop = (
    <Why no={no}>
      <Button variant="ghost" disabled={!!no} pending={stopping.spinning} onClick={() => void stopRun(r, stopping.track)}>
        Stop
      </Button>
    </Why>
  );
  const start = async () => {
    const gone = lost(r.items.filter((i) => i.source !== "none" && here(i.resourceId)), r.at, tz, now);
    const removes = removesText(r.removes ?? []);
    const empty = r.items.filter((i) => i.source === "none").map((i) => i.name);
    const body = [
      `“${envName}” stops for ${downMs === null ? "a while" : `about ${lag(downMs)}`}.`,
      gone && `What was written since goes out of use: ${gone}.`,
      removes && `${removes}.`,
      empty.length > 0 && `Starts without data: ${names(empty, 6)}.`,
      undoMs !== undefined && `It can be undone for ${lag(undoMs)}, then the data from before is deleted.`,
    ];
    if (await confirm({ title: `Go back to ${shortStamp(ms(r.at), tz, now)} now?`, body: body.filter(Boolean).join("\n"), confirmLabel: "Switch", approve: true })) await switching.track(act(travelApi.switch(r.id)));
  };
  const again = (
    <Button variant="secondary" onClick={() => go({ at: ms(r.at) })}>
      Look at this moment again
    </Button>
  );
  const first = undoFirst(runs, r) && "Undo the newer one first";
  switch (r.state) {
    case "preparing":
      return (
        <>
          <WhyLine no={no} />
          {stop}
        </>
      );
    case "ready":
      return (
        <>
          <WhyLine no={no} />
          {stop}
          <Why no={no}>
            <Button variant="primary" disabled={!!no} pending={switching.spinning} onClick={() => void start()}>
              Switch now…
            </Button>
          </Why>
        </>
      );
    case "done":
      if (deleted(r)) return again;
      if (r.mode === "copy")
        return (
          <Button
            variant="primary"
            onClick={() => {
              onClose();
              openCopy(r);
            }}
          >
            Open the copy
          </Button>
        );
      return canUndo(r, now) ? (
        <>
          <WhyLine no={no} rest={first} />
          <Why no={no || first}>
            <Button variant="secondary" disabled={!!no || !!first} onClick={onUndo}>
              Undo…
            </Button>
          </Why>
        </>
      ) : null;
    case "failed":
    case "aborted":
    case "undone":
      return again;
    default:
      return null;
  }
}
