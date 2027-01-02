// Switch over and Promote (D360): choose the member, read what it costs, agree.
// The dialog asks the server with the same call but without the name, which
// changes nothing and answers with the consequence, or with what is against it.
// So the number on screen is the server's, and a promotion that would make two
// primaries is stopped before anyone has typed a name.
//
// The two questions stay apart on purpose, as Patroni keeps its
// switchover and failover: one is planned and loses nothing, the other is
// for a primary that is gone. A machine that can't be reached may still take
// writes, so only a person who switched it off can say that it is off.
import { useQuery } from "@tanstack/react-query";
import { AlertTriangle } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { problemOf } from "@/backups/logic";
import { Checkbox } from "@/envs/parts";
import { useReduce, useSpring } from "@/lib/motion";
import { NodeTag } from "@/nodes/parts";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Choice } from "@/ui/choice";
import { HoldButton, TypedName } from "@/ui/confirm";
import { Dialog } from "@/ui/dialog";
import { Skeleton } from "@/ui/skeleton";
import { dk } from "../queries";
import type { HaView } from "../store";
import { HaProblem, MemberName } from "./bits";
import { answerOf, bestOf, cannotSwitchTo, inOrder, lagText, lossText, stateText, type Answer, type HaMember } from "./ha-logic";
import { act, ask, nameOf, showAvailability, useHa, type Target } from "./ha-ops";

const Grow = ({ children }: { children: ReactNode }) => {
  const spring = useSpring("snappy");
  return (
    <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
      <div className="p-px">{children}</div>
    </motion.div>
  );
};

export function MoveDialog({ envId, id, view: first, to: asked, open, onClose }: Target & { view: Exclude<HaView, "wizard">; to?: string; open: boolean; onClose(): void }) {
  const t = { envId, id };
  const s = useHa(t).data;
  const [view, setView] = useState(first);
  const [picked, setPicked] = useState(asked);
  const [stillOn, setStillOn] = useState<Extract<Answer, { kind: "still_on" }> | null>(null);
  const [off, setOff] = useState(false);
  const [text, setText] = useState("");
  const [shake, setShake] = useState(0);
  const [error, setError] = useState<unknown>(null);
  const typedSetting = useSetting("ui.feedback.typed_confirm");
  const skip = useSetting("ui.danger.skip_confirm");
  const reduce = useReduce();
  const spring = useSpring("snappy");

  // store-read-ok: the name when it opened, which people also type to confirm
  const name = nameOf(t);
  const promote = view === "promote";
  const typed = promote && !skip && typedSetting;
  const hold = promote && !skip && !typedSetting;
  // "" lets the server take the best one: it may know more by then.
  const to = picked ?? "";
  // Chosen once: lags change every few seconds, and the choice must not jump with them.
  const best = promote || !s || picked !== undefined ? undefined : bestOf(s);
  if (best) setPicked(best.id);
  const member = s?.members.find((m) => m.id === to);

  // Asked again when the choice changes, and when the group does while this is open.
  const about: readonly unknown[] = dk.haAsk(id, view, to);
  const q = useQuery({
    queryKey: [...about, off, s?.primary ?? "", s?.op?.startedAt ?? ""],
    queryFn: () => ask(t, { action: view, to: to || undefined, machineIsOff: off || undefined }),
    enabled: open && !!s,
    retry: false,
    staleTime: 0,
    gcTime: 0,
    meta: { asks: true },
    // The last answer to the same question stays until the new one is here: its button must not vanish under the pointer.
    placeholderData: (last, was) => (about.every((k, i) => was?.queryKey[i] === k) ? last : undefined),
  });
  const answer = q.data;
  if (answer?.kind === "still_on" && !stillOn) setStillOn(answer);

  const named = !typed || text.trim() === name;
  const ready = answer?.kind === "ready" && !q.isFetching && (!promote || !stillOn || off);

  const run = async () => {
    setError(null);
    try {
      await act(t, { action: view, to: to || undefined, machineIsOff: off || undefined });
      onClose();
      showAvailability(t);
    } catch (err) {
      const a = answerOf(err, s);
      if (a.kind === "still_on") {
        setStillOn(a);
        setOff(false);
      } else setError(a.kind === "ready" ? problemOf(err) : err);
    }
  };
  const submit = () => (named ? (ready ? run() : undefined) : setShake((n) => n + 1));

  const latest = error ? answerOf(error) : answer;
  const against = latest?.kind === "no" || latest?.kind === "primary_answers" ? latest.problem : null;
  const answers = latest?.kind === "primary_answers";
  const says = (answer?.kind === "ready" && answer.says) || (promote ? lossText(member) : "Open connections end, and writes stop for a few seconds.");

  const pick = (m: HaMember) => {
    const no = promote ? (m.nodeGone || m.state === "silent" ? stateText(m, s) : false) : s?.primary === m.id ? "Takes the writes now" : cannotSwitchTo(s, m);
    return (
      <Choice
        key={m.id}
        group="ha-member"
        on={to === m.id}
        disabled={no}
        title={
          <span className="flex min-w-0 items-center gap-2">
            <MemberName name={m.name} />
            <NodeTag name={m.nodeName} />
          </span>
        }
        text={stateText(m, s)}
        end={lagText(m)}
        onPick={() => setPicked(m.id)}
      />
    );
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={promote ? `Promote a member of ${name}?` : `Switch ${name} over?`}
      description={promote ? "The primary does not answer. Another member takes the writes without it." : "Another member becomes the primary. This is planned, and nothing is lost."}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          {hold ? (
            <HoldButton disabled={!ready} onConfirm={() => void run()}>
              Promote
            </HoldButton>
          ) : (
            <Button variant={promote ? "danger" : "primary"} disabled={!ready || !named} onClick={() => run()}>
              {promote ? "Promote" : "Switch over"}
            </Button>
          )}
        </>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          if (!hold) void submit();
        }}
      >
        <fieldset className="flex flex-col gap-1.5">
          <legend className="mb-1.5 text-xs font-medium text-fg-muted">The new primary</legend>
          {!s ? (
            Array.from({ length: 3 }, (_, i) => <Skeleton key={i} className="h-14 rounded-md" />)
          ) : (
            <>
              {promote && <Choice group="ha-member" on={to === ""} title="The best one" text="Kild takes the member that lacks the least." onPick={() => setPicked("")} />}
              {inOrder(s.members).map(pick)}
            </>
          )}
        </fieldset>

        {/* What it costs. As tall for every member, so choosing one moves nothing. */}
        <div className="relative min-h-10" aria-live="polite">
          <AnimatePresence initial={false} mode="popLayout">
            <motion.p
              key={says}
              initial={{ opacity: 0, y: reduce ? 0 : 4 }}
              animate={{ opacity: 1, y: 0 }}
              exit={{ opacity: 0, transition: { duration: 0.1 } }}
              transition={spring}
              className={promote ? "text-[13px] font-medium text-pretty text-fg" : "text-[13px] text-pretty text-fg-muted"}
            >
              {says}
            </motion.p>
          </AnimatePresence>
        </div>

        <AnimatePresence initial={false}>
          {promote && stillOn && !answers && (
            <Grow key="still-on">
              <div className="flex flex-col gap-2 rounded-md bg-warning/8 p-3 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]">
                <div role="alert" className="flex items-start gap-2 text-xs">
                  <AlertTriangle size={14} aria-hidden className="mt-0.5 shrink-0 text-warning" />
                  <div className="min-w-0">
                    <p className="font-medium text-fg">{stillOn.problem.what}</p>
                    <p className="mt-0.5 text-pretty text-fg-muted">{stillOn.problem.why}</p>
                  </div>
                </div>
                {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- Checkbox renders the input inside */}
                <label className="relative flex min-h-8 items-center gap-2.5 text-[13px] text-fg select-none">
                  <Checkbox checked={off} onChange={setOff} />
                  I switched {stillOn.machine} off, or cut {stillOn.many ? "their" : "its"} power
                </label>
              </div>
            </Grow>
          )}
          {against && (
            <Grow key="against">
              <HaProblem
                problem={against}
                actions={
                  answers && promote ? (
                    <Button
                      size="xs"
                      onClick={() => {
                        setError(null);
                        setPicked(undefined);
                        setView("switchover");
                      }}
                    >
                      Switch over instead
                    </Button>
                  ) : (
                    <Button size="xs" onClick={() => (setError(null), q.refetch())}>
                      Try again
                    </Button>
                  )
                }
              />
            </Grow>
          )}
          {typed && !answers && (
            <Grow key="name">
              <TypedName name={name} value={text} onChange={setText} shake={shake} />
            </Grow>
          )}
        </AnimatePresence>
        {promote && <p className="text-xs text-pretty text-fg-subtle">When the old primary comes back, it follows the new one by itself.</p>}
        {/* Enter in the name field sends the form. */}
        <button type="submit" className="hidden" tabIndex={-1} aria-hidden />
      </form>
    </Dialog>
  );
}
