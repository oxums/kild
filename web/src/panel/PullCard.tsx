// The image pull of a starting deployment (D83), as a card under its deploy logs:
// one overall bar (bytes, %, speed, time left; a sweeping bar while no size is known),
// then "Extracting…", and a disclosure with a compact per-layer list. It shows while
// the pull runs, stays a moment after it succeeds and folds away with a spring; a
// failed pull stays, saying what happened and how to fix it. With other machines it is
// also the image on its way: from the one that built it, and to the one it runs on (D412).
//
// Progress-bar practice it follows: NN/g "Progress Indicators Make a Slow System Less
// Insufferable" (a determinate bar with time left for waits over 10 s, a looped
// indicator only when the length is unknown); Harrison et al., "Rethinking the Progress
// Bar" (UIST 2007): bars that stall or go backwards feel slowest, so the bar only moves
// forward and the percent holds at 99 until it is really done; and Docker's own pull
// output (per-layer lines: Waiting, Downloading, Verifying, Extracting, Pull complete,
// Already exists) for the layer list.
import { CircleAlert, CircleCheck, ChevronRight, Copy, Layers } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import type { ImagePull } from "@/api/types";
import { bytes, duration } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { usePull } from "@/live/pull";
import { writeSetting } from "@/settings/screen-write";
import { getSetting, useSetting } from "@/settings/store";
import { useContextMenu } from "@/ui/context-menu";
import { SpinnerClassic } from "@/ui/spinners";
import { CopyButton, copyText } from "./CopyButton";
import { etaLabel, failureTitle, layerFraction, layerLabel, layersDone, pullActive, pullFraction, pullPercent, pullSize, pullSpeed, pullTitle, pullVisible } from "@/lib/pull-format";

/** The card for one deployment's pull; renders nothing when there is no pull to show. */
export function PullCard({ deploymentId }: { deploymentId: string }) {
  const p = usePull(deploymentId);
  const spring = useSpring("snappy");
  // The last state the card showed; a success right after it (seen live) lingers for ui.pull.linger.
  const [last, setLast] = useState<ImagePull | null>(null);
  if (pullVisible(p) && last !== p) setLast(p);
  const justDone = p?.phase === "done" && !p.cached && pullActive(last ?? undefined);
  const [lingerOver, setLingerOver] = useState(false);
  useEffect(() => {
    if (!justDone) return;
    const t = setTimeout(() => setLingerOver(true), getSetting("ui.pull.linger"));
    return () => clearTimeout(t);
  }, [justDone]);
  const shown = pullVisible(p) || (justDone && !lingerOver) ? p : undefined;
  return (
    <AnimatePresence initial={false}>
      {shown && (
        <motion.div
          key="pull"
          initial={{ height: 0, opacity: 0 }}
          animate={{ height: "auto", opacity: 1 }}
          exit={{ height: 0, opacity: 0 }}
          transition={spring}
          className="-mx-1 overflow-hidden px-1"
        >
          <div className="pt-2 pb-1">
            <Card p={shown} />
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function Card({ p }: { p: ImagePull }) {
  const failed = p.phase === "failed";
  const done = p.phase === "done";
  // The bar only ever moves forward: totals grow as the registry names more layer sizes.
  const f = pullFraction(p);
  const [most, setMost] = useState(0);
  if (f !== undefined && f > most) setMost(f);
  const fraction = f === undefined ? undefined : Math.max(most, f);
  const openSetting = useSetting("ui.pull.layers_open");
  const [open, setOpen] = useState(openSetting);
  const onMenu = useContextMenu(() => [
    { kind: "item", label: "Copy image name", icon: Copy, disabled: p.image ? false : "It gets its name once it is on the server", onSelect: () => void copyText(p.image, "the image name") },
    ...(p.error ? [{ kind: "item" as const, label: "Copy error", icon: Copy, onSelect: () => void copyText(p.error!, "the error") }] : []),
    { kind: "separator" },
    {
      kind: "item",
      label: open ? "Hide layers" : "Show layers",
      icon: Layers,
      disabled: p.layers.length ? false : p.image ? "The registry has not listed the image's layers yet." : "They are counted together while they come from the machine that built them",
      onSelect: () => setOpen(!open),
    },
    { kind: "item", label: "Show layers by default", icon: Layers, checked: openSetting, onSelect: () => void writeSetting("ui.pull.layers_open", !openSetting) },
  ]);
  const title = failed ? failureTitle(p) : pullTitle(p);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut: the image name is selectable, the error has a copy button, layers a toggle
    <section
      aria-label={p.to ? `The image on its way to ${p.to}` : `Image pull of ${p.image}`}
      onContextMenu={onMenu}
      className={cn(
        "rounded-lg border bg-surface px-3 py-2.5 shadow-[0_1px_2px_var(--color-shadow)]",
        failed ? "border-crashed/40" : "border-line",
      )}
    >
      <header className="flex h-5 min-w-0 items-center gap-2 text-[13px]">
        <span className={cn("grid size-4 shrink-0 place-items-center", failed ? "text-crashed" : done ? "text-live" : "text-building")}>
          <AnimatePresence initial={false} mode="popLayout">
            <PhaseIcon key={failed ? "failed" : done ? "done" : "pulling"} failed={failed} done={done} />
          </AnimatePresence>
        </span>
        <span aria-live="polite" className={cn("shrink-0 font-medium", failed ? "text-crashed" : "text-fg")}>
          {title}
        </span>
        <span className={cn("min-w-0 truncate text-xs text-fg-muted", !p.to && "font-mono")} title={p.image || undefined}>
          {p.to ? `to ${p.to}` : p.image}
        </span>
        <span className="flex-1" />
        {!failed && fraction !== undefined && (
          <span className="shrink-0 font-mono text-xs text-fg-muted tabular">{pullPercent(fraction, done || p.phase === "extracting")}%</span>
        )}
      </header>
      {failed ? (
        <div className="mt-1.5 flex items-start gap-1">
          <p className="min-w-0 flex-1 text-xs leading-5 break-words whitespace-pre-wrap text-fg-muted select-text">{p.error || "The container backend did not say why."}</p>
          {p.error && <CopyButton text={p.error} what="the error" />}
        </div>
      ) : (
        <>
          <Bar p={p} f={fraction} />
          <div className="mt-1.5 flex h-5 min-w-0 items-center gap-2 font-mono text-2xs text-fg-subtle">
            <Meta p={p} />
            <span className="flex-1" />
            {p.layers.length > 0 && (
              <button
                type="button"
                aria-expanded={open}
                onClick={() => setOpen(!open)}
                className="k-ring inline-flex h-5 shrink-0 items-center gap-1 rounded-full px-1.5 font-sans font-medium text-fg-subtle transition-[color,background-color,scale] duration-150 ease-out hover:bg-tint/[0.05] hover:text-fg-muted active:scale-[0.96]"
              >
                <ChevronRight size={12} aria-hidden className={cn("transition-transform duration-200 ease-out", open && "rotate-90")} />
                <span className="tabular">{p.phase === "extracting" || done ? layersDone(p) : `${p.layers.length} layer${p.layers.length === 1 ? "" : "s"}`}</span>
              </button>
            )}
          </div>
        </>
      )}
      <LayerList p={p} open={open && !failed} />
    </section>
  );
}

function PhaseIcon({ failed, done }: { failed: boolean; done: boolean }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <motion.span
      className="grid place-items-center"
      initial={{ opacity: 0, scale: reduce ? 1 : 0.5, filter: reduce ? "none" : "blur(2px)" }}
      animate={{ opacity: 1, scale: 1, filter: "blur(0px)", transition: spring }}
      exit={{ opacity: 0, scale: reduce ? 1 : 0.5, transition: { duration: 0.1 } }}
    >
      {failed ? <CircleAlert size={14} aria-hidden /> : done ? <CircleCheck size={14} aria-hidden /> : <SpinnerClassic size={13} />}
    </motion.span>
  );
}

function Bar({ p, f }: { p: ImagePull; f: number | undefined }) {
  const spring = useSpring("gentle");
  const pct = f === undefined ? undefined : pullPercent(f, p.phase === "done" || p.phase === "extracting");
  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a spring-animated bar; <progress> can't be animated this way
    <div role="progressbar"
      aria-label={p.to ? `Sending the image to ${p.to}` : `Pulling ${p.image}`}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={pct}
      aria-valuetext={pct === undefined ? "Finding the image's size" : `${pct}%, ${pullSize(p)}`}
      className={cn("relative mt-2 h-1.5 overflow-hidden rounded-full bg-tint/[0.08]", p.phase === "done" ? "text-live" : "text-building")}
    >
      {f === undefined ? (
        <span aria-hidden className="k-indeterminate" />
      ) : (
        <motion.span
          aria-hidden
          className={cn("absolute inset-0 origin-left rounded-full", p.phase === "done" ? "bg-live" : "bg-building", p.phase === "extracting" && "motion-safe:animate-pulse")}
          initial={false}
          animate={{ scaleX: f }}
          transition={spring}
        />
      )}
    </div>
  );
}

/** "640mb of 1.6gb · 24mb/s · 40s left", "Extracting 9 of 12 layers", "1.6gb in 48s". */
function Meta({ p }: { p: ImagePull }) {
  const parts: string[] = [];
  if (p.phase === "resolving") parts.push("Reading the image's manifest…");
  else if (p.phase === "extracting") parts.push(`${bytes(p.totalBytes, 1)} ${p.to ? "sent" : "downloaded"}`, "unpacking the layers…");
  else if (p.phase === "done" && p.savedBytes) parts.push(bytes(p.totalBytes - p.savedBytes, 1), `${bytes(p.savedBytes, 1)} from ${p.savedFrom}`); // the title says "Sent"
  else if (p.phase === "done") parts.push(`${bytes(p.totalBytes, 1)} in ${duration((p.finishedAtMs ?? p.startedAtMs) - p.startedAtMs)}`);
  else {
    parts.push(pullSize(p));
    const speed = pullSpeed(p);
    if (speed) parts.push(speed);
    const eta = etaLabel(p.etaMs);
    if (eta) parts.push(eta);
  }
  return <span className="min-w-0 truncate tabular">{parts.join(" · ")}</span>;
}

function LayerList({ p, open }: { p: ImagePull; open: boolean }) {
  const spring = useSpring("snappy");
  return (
    <AnimatePresence initial={false}>
      {open && p.layers.length > 0 && (
        <motion.div
          key="layers"
          initial={{ height: 0, opacity: 0 }}
          animate={{ height: "auto", opacity: 1 }}
          exit={{ height: 0, opacity: 0 }}
          transition={spring}
          className="overflow-hidden"
        >
          <ul className="mt-2 max-h-48 overflow-y-auto border-t border-line pt-1.5 font-mono text-2xs">
            {p.layers.map((l) => (
              <LayerRow key={l.id} l={l} />
            ))}
          </ul>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function LayerRow({ l }: { l: ImagePull["layers"][number] }) {
  const f = layerFraction(l);
  const spring = useSpring("gentle");
  const settled = l.status === "done" || l.status === "exists";
  return (
    <li className="grid h-5 grid-cols-[6.5rem_1fr_6rem_7.5rem] items-center gap-2">
      <span className="truncate text-fg-muted">{l.id}</span>
      <span className={cn("relative h-1 overflow-hidden rounded-full bg-tint/[0.08]", settled ? "text-fg-faint" : "text-building")}>
        {f === undefined ? (
          <span aria-hidden className="k-indeterminate" />
        ) : (
          <motion.span
            aria-hidden
            className={cn("absolute inset-0 origin-left rounded-full", l.status === "exists" ? "bg-fg-faint" : l.status === "done" ? "bg-live/70" : "bg-building")}
            initial={false}
            animate={{ scaleX: f }}
            transition={spring}
          />
        )}
      </span>
      <span className={cn("truncate font-sans", settled ? "text-fg-subtle" : "text-fg-muted")}>{layerLabel[l.status] ?? l.status}</span>
      <span className="truncate text-right text-fg-subtle tabular">
        {l.status === "exists" ? "" : l.status === "downloading" && l.total > 0 ? `${bytes(l.current, 1)} / ${bytes(l.total, 1)}` : l.total > 0 ? bytes(l.total, 1) : ""}
      </span>
    </li>
  );
}

