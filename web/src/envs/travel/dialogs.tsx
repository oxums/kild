// The questions of time travel. Each says what it does to this environment, by
// name and time, and what can be taken back (nngroup.com/articles/
// confirmation-dialog: be specific, offer an undo, and let people type a word
// only for what is dangerous and rare).
import { useEffect, useRef, useState, type ReactNode } from "react";
import { problemOf } from "@/backups/logic";
import { ProblemCard } from "@/backups/parts";
import { shortStamp } from "@/backups/pitr/time";
import type { Problem } from "@/backups/types";
import { localZone } from "@/gates/time";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button, useBusy } from "@/ui/button";
import { HoldButton, TypedName } from "@/ui/confirm";
import { Dialog } from "@/ui/dialog";
import { FieldTitle, Input } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { queryClient } from "@/app/queryClient";
import { Unread } from "../life/parts";
import { travelApi, type Ask, type Plan, type Point, type Run } from "./api";
import { canUndo, copyName, holds, lag, lost, names, notStarted, removesText } from "./logic";
import { namePoint } from "./ops";
import { putRun, useRun, useServerTime } from "./queries";

const ms = (iso: string) => Date.parse(iso);
const many = (n: number, one: string) => `${n} ${one}${n === 1 ? "" : "s"}`;

/** Runs what a dialog asks for, however often Enter is pressed; what went wrong stays in it, in its place. onStale: the plan is not today's. */
function useSend(onDone: (r: Run) => void, onStale?: () => void) {
  const [problem, setProblem] = useState<Problem | null>(null);
  const [refused, setRefused] = useState(0);
  const { spinning, track } = useBusy();
  const sent = useRef(false); // also after it worked: the dialog is closing
  const send = async (f: () => Promise<Run>) => {
    if (sent.current) return;
    sent.current = true;
    setProblem(null);
    const going = f();
    void track(going);
    try {
      const r = await going;
      putRun(queryClient, r);
      onDone(r);
    } catch (e) {
      sent.current = false;
      setRefused((n) => n + 1);
      const p = problemOf(e);
      if (p.code === "plan_stale" && onStale) return onStale();
      setProblem(p);
    }
  };
  return { problem, send, spinning, refused };
}

const Facts = ({ children }: { children: ReactNode }) => <ul className="flex list-disc flex-col gap-1 pl-4 text-pretty text-fg-muted marker:text-fg-faint">{children}</ul>;

interface Starting {
  envId: string;
  envName: string;
  ask: Ask;
  plan: Plan;
  open: boolean;
  onClose(): void;
  onStarted(r: Run): void;
  /** Something changed since the plan was read. */
  onStale(): void;
}

export function CopyDialog({ envId, envName, ask, plan, taken, open, onClose, onStarted, onStale }: Starting & { taken: string[] }) {
  const tz = localZone();
  const now = useServerTime();
  const [name, setName] = useState(() => copyName(envName, ms(plan.at), tz, taken));
  const { problem, send, spinning } = useSend(onStarted, onStale);
  const input = useRef<HTMLInputElement>(null);
  const start = () => send(() => travelApi.start(envId, { ...ask, mode: "copy", token: plan.token, name: name.trim() }));
  const absent = plan.rows.filter((r) => r.inCopy === "absent").map((r) => r.name);
  const empty = plan.rows.filter((r) => r.inCopy === "empty").map((r) => r.name);
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="sm"
      initialFocus={input}
      title="Open as a copy"
      description={`A new environment with everything of ${shortStamp(ms(plan.at), tz, now)}. “${envName}” is not touched.`}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" disabled={!name.trim()} pending={spinning} onClick={start}>
            Open the copy
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        <div className="flex flex-col gap-1.5">
          <FieldTitle label="Name" htmlFor="travel-copy" className="text-xs font-medium text-fg-muted" />
          <Input id="travel-copy" ref={input} value={name} maxLength={63} autoComplete="off" onChange={(e) => setName(e.target.value)} onKeyDown={(e) => e.key === "Enter" && name.trim() && void start()} />
        </div>
        {(absent.length > 0 || empty.length > 0 || plan.copyNotes.length > 0) && (
          <Facts>
            {absent.length > 0 && <li>Not in it: {names(absent, 6)}</li>}
            {empty.length > 0 && <li>Without data: {names(empty, 6)}</li>}
            {plan.copyNotes.map((n) => (
              <li key={n}>
                <SettingText text={n} />
              </li>
            ))}
          </Facts>
        )}
        {problem && <ProblemCard problem={problem} />}
      </div>
    </Dialog>
  );
}

/** Asks for the environment's name, or for a hold where names aren't typed (ui.feedback.typed_confirm). That button fires once: a refusal gives a new one. */
function useNamed(name: string, { spinning, refused }: { spinning: boolean; refused: number }) {
  const typed = useSetting("ui.feedback.typed_confirm");
  const [text, setText] = useState("");
  const [shake, setShake] = useState(0);
  const input = useRef<HTMLInputElement>(null);
  const hold = useRef<HTMLButtonElement>(null);
  // The new one takes the place of the one that had the focus: that is on what is around it now.
  useEffect(() => {
    if (refused && document.activeElement?.contains(hold.current)) hold.current?.focus();
  }, [refused]);
  const ok = !typed || text.trim() === name;
  return {
    input,
    field: typed && <TypedName name={name} value={text} onChange={setText} shake={shake} ref={input} />,
    button: (label: string, run: () => Promise<unknown>) =>
      typed ? (
        <Button variant="danger" disabled={!ok} pending={spinning} onClick={run}>
          {label}
        </Button>
      ) : (
        <HoldButton key={refused} ref={hold} onConfirm={() => void run()}>
          {label}
        </HoldButton>
      ),
    submit: (run: () => Promise<unknown>) => (ok ? void run() : setShake((n) => n + 1)),
    typed,
  };
}

export function BackDialog({ envId, envName, ask, plan, downMs, open, onClose, onStarted, onStale }: Starting & { downMs: number | null }) {
  const tz = localZone();
  const now = useServerTime();
  const [wait, setWait] = useState(false);
  const { problem, send, ...sending } = useSend(onStarted, onStale);
  const named = useNamed(envName, sending);
  const start = () => send(() => travelApi.start(envId, { ...ask, mode: "back", token: plan.token, auto: !wait, confirm: envName }));
  const gone = lost(plan.rows.filter((r) => r.does === "returns"), plan.at, tz, now);
  const removes = removesText(plan.rows.filter((r) => r.does === "removed").map((r) => ({ name: r.name, data: holds(r) })));
  const empty = plan.rows.filter((r) => r.does === "empty").map((r) => r.name);
  const down = plan.rows.filter(notStarted).map((r) => r.name);
  const changes = plan.what === "everything" ? plan.head - plan.revision : 0;
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="sm"
      initialFocus={named.typed ? named.input : undefined}
      title={`Go back to ${shortStamp(ms(plan.at), tz, now)}?`}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          {named.button("Go back", start)}
        </>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          if (named.typed) named.submit(start);
        }}
      >
        <Facts>
          <li>
            “{envName}” stops for {downMs === null ? "a while" : `about ${lag(downMs)}`}, once every copy is ready
          </li>
          {gone && <li>Takes out what was written since: {gone}</li>}
          {changes > 0 && <li>Takes back {many(changes, "change")} of settings</li>}
          {plan.what === "data" && <li>Today's settings and versions stay</li>}
          {removes && <li>{removes}</li>}
          {empty.length > 0 && <li className="text-warning">Starts without data: {names(empty, 6)}</li>}
          {down.length > 0 && <li className="text-warning">Not started, as it was then: {names(down, 6)}</li>}
          {plan.rotated.length > 0 && <li className="text-warning">Old secrets are in use again: {names(plan.rotated, 6)}. Rotate them once more afterwards</li>}
          <li className="text-fg">It can be undone for {lag(plan.undoKeepMs)}, then the data from before is deleted</li>
        </Facts>
        <div className="flex items-center justify-between gap-3 text-fg">
          <span id="travel-wait">Ask me before it stops</span>
          <Switch aria-label="Ask me before it stops" checked={wait} onCheckedChange={setWait} />
        </div>
        {named.field}
        {problem && <ProblemCard problem={problem} />}
      </form>
    </Dialog>
  );
}

/** no: why this person can't. */
export function UndoDialog({ run, envName, no, open, onClose, onStarted }: { run: Run; envName: string; no: string | false; open: boolean; onClose(): void; onStarted(r: Run): void }) {
  const q = useRun(run.id);
  const { problem, send, ...sending } = useSend(onStarted);
  const named = useNamed(envName, sending);
  const since = q.data?.since;
  const state = q.data?.run.state;
  const tz = localZone();
  const now = useServerTime();
  // Somebody else was faster, or its time is over. Not while this closes after its own undo, nor before it is known what it takes back: that may have failed, or wait for the connection.
  const over = open && q.data && (!canUndo(q.data.run, now) || (!since && q.fetchStatus === "idle" && !q.error));
  const undo = () => send(() => travelApi.undo(run.id, envName));
  const blocked = since?.problem;
  const also = since ? [since.revisions > 0 && `${many(since.revisions, "change")} of settings`, since.resources.length > 0 && `what was changed or deployed since: ${names(since.resources, 6)}`].filter(Boolean).join(", and ") : "";
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="sm"
      initialFocus={named.typed && since && !blocked && !over && !no ? named.input : undefined}
      title="Undo going back?"
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            {blocked || over || no ? "Close" : "Cancel"}
          </Button>
          {since && !blocked && !over && !no && named.button("Undo", undo)}
        </>
      }
    >
      <form
        className="flex min-h-24 flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          if (named.typed && since && !blocked && !over && !no) named.submit(undo);
        }}
      >
        {over ? (
          <p className="text-pretty text-fg-muted">{state === "undoing" ? "Somebody is undoing it already." : state === "undone" ? "It is undone already." : "The time for it is over."}</p>
        ) : !since ? (
          q.error ? (
            <Unread error={q.error} again={() => q.refetch()} />
          ) : (
            <Skeleton className="h-20" />
          )
        ) : blocked ? (
          <ProblemCard problem={problemOf(blocked)} />
        ) : (
          <>
            <Facts>
              <li>
                “{envName}” stops for a while and is again as it was{run.downFrom ? ` at ${shortStamp(ms(run.downFrom), tz, now)}` : " before"}
              </li>
              {also && <li>Taken back with it: {also}</li>}
              {since.added.length > 0 && <li>Removes what was added since: {names(since.added, 6)}</li>}
              <li>What was written since stays in volumes beside it for {lag(since.undoKeepMs)}</li>
              {since.stays.length > 0 && <li>Marked since, so left as it is now: {names(since.stays, 6)}</li>}
              {since.drops.length > 0 && (
                <li>
                  What {names(since.drops, 6)} had before is deleted after {lag(since.undoKeepMs)}
                </li>
              )}
            </Facts>
            {no ? <p className="text-pretty text-fg">{no}.</p> : named.field}
          </>
        )}
        {problem && <ProblemCard problem={problem} />}
      </form>
    </Dialog>
  );
}

export function NameDialog({ point, open, onClose }: { point: Point; open: boolean; onClose(): void }) {
  const [name, setName] = useState(point.name);
  const input = useRef<HTMLInputElement>(null);
  const save = async () => {
    if (await namePoint(point, name.trim())) onClose();
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="sm"
      initialFocus={input}
      title="Name this point"
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={save}>
            Save
          </Button>
        </>
      }
    >
      <Input ref={input} aria-label="Name" value={name} maxLength={100} placeholder="Before the big migration" autoComplete="off" onChange={(e) => setName(e.target.value)} onKeyDown={(e) => e.key === "Enter" && void save()} />
    </Dialog>
  );
}
