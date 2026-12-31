// On the canvas, at the top: a run while it goes on, and after going back in
// place its undo for as long as there is one (a fixed window to take it back, as
// PlanetScale's schema reverts have), below the news of what was tried after it.
// Closed, it stays away in this browser; the history keeps the same line.
import { CopyPlus, Eye, RotateCcw, Square, TriangleAlert, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useSyncExternalStore, type Ref } from "react";
import { useProjects } from "@/api/queries";
import { hereMention, mentionItem } from "@/assistant/mention-menu";
import { localZone } from "@/gates/time";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { SpinnerClassic } from "@/ui/spinners";
import { setLifeUi } from "../life/store";
import type { Run } from "./api";
import { canUndo, canStop, deniedOf, noticesOf, openRun, runLine } from "./logic";
import { openCopy, stopRun } from "./ops";
import { useDeleted, useRuns, useServerTime, useTravel } from "./queries";

const KEY = "kild.travel.hidden";
const subs = new Set<() => void>();
const hidden = () => localStorage.getItem(KEY) ?? "";
function hide(id: string) {
  localStorage.setItem(KEY, [id, ...hidden().split(",")].slice(0, 20).join(","));
  subs.forEach((f) => f());
}
const subscribe = (f: () => void) => {
  subs.add(f);
  return () => void subs.delete(f);
};

export function UndoBar({ envId }: { envId: string }) {
  const on = useSetting("ui.travel.undo_bar");
  const news = useSetting("ui.travel.news_for");
  const runs = useRuns(envId).data; // also without the bar: the palette's undo looks at them
  const closed = useSyncExternalStore(subscribe, hidden);
  const deleted = useDeleted();
  const now = useServerTime();
  const told = noticesOf(runs?.filter((r) => !deleted(r)), now, news, closed.split(","));
  return (
    // On a phone the canvas is wider than the screen: in the middle of what is seen of it first.
    <output className="pointer-events-none absolute inset-x-0 top-3 z-10 flex flex-col items-center gap-1.5 px-3 max-sm:right-auto max-sm:w-[calc(100vw-24px)]">
      <AnimatePresence mode="popLayout">{on && told.map((r) => <Bar key={r.id} r={r} now={now} />)}</AnimatePresence>
    </output>
  );
}

function Bar({ r, now, ref }: { r: Run; now: number; ref?: Ref<HTMLDivElement> }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const going = openRun(r);
  const copy = r.state === "done" && r.mode === "copy";
  const guarded = useProjects().data?.environments.find((e) => e.id === r.environmentId)?.protected;
  const no = deniedOf(useTravel(r.environmentId, canStop(r)).data, guarded).undo;
  const show = (ask?: "undo") => setLifeUi({ history: { envId: r.environmentId, run: r.id, ask } });
  const menu = useContextMenu(() => [
    { kind: "item", label: "Show it", icon: Eye, onSelect: () => show() },
    ...(canUndo(r, now) ? [{ kind: "item" as const, label: "Undo…", icon: RotateCcw, onSelect: () => show("undo") }] : []),
    ...(copy ? [{ kind: "item" as const, label: "Open the copy", icon: CopyPlus, onSelect: () => openCopy(r) }] : []),
    ...(canStop(r) ? [{ kind: "item" as const, label: "Stop", icon: Square, disabled: no, onSelect: () => void stopRun(r) }] : []),
    mentionItem(hereMention(copy ? r.intoEnvironmentId : r.environmentId)),
    { kind: "separator" },
    { kind: "item", label: "Hide", icon: X, disabled: going ? "It is not over yet" : false, onSelect: () => hide(r.id) },
  ]);
  const away = { y: reduce ? 0 : -14, opacity: 0 };
  return (
    <motion.div
      ref={ref}
      layout={reduce ? false : "position"}
      onContextMenu={menu}
      initial={away}
      animate={{ y: 0, opacity: 1 }}
      exit={{ ...away, transition: { duration: 0.15 } }}
      transition={spring}
      className="pointer-events-auto flex h-9 max-w-full min-w-0 items-center gap-0.5 rounded-full bg-overlay p-1 shadow-pop backdrop-blur-xl"
    >
      <Button size="sm" variant="ghost" className="min-w-0 shrink rounded-full text-fg [&>span]:min-w-0" onClick={() => show()}>
        {going && r.state !== "ready" ? <SpinnerClassic size={14} /> : r.state === "failed" ? <TriangleAlert className="text-danger" aria-hidden /> : r.mode === "copy" ? <CopyPlus aria-hidden /> : <RotateCcw aria-hidden />}
        <span className="truncate tabular">{runLine(r, localZone(), now)}</span>
      </Button>
      {canUndo(r, now) && (
        <Button size="sm" variant="secondary" className="rounded-full" onClick={() => show("undo")}>
          Undo…
        </Button>
      )}
      {copy && (
        <Button size="sm" variant="secondary" className="rounded-full" onClick={() => openCopy(r)}>
          Open
        </Button>
      )}
      {r.state === "ready" && (
        <Button size="sm" variant="primary" className="rounded-full" onClick={() => show()}>
          Switch…
        </Button>
      )}
      {!going && <IconButton label="Hide" size="icon-sm" icon={X} className="rounded-full" onClick={() => hide(r.id)} />}
    </motion.div>
  );
}
