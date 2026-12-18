// Pause beside Restart in the deployment sheet; Resume (play) while paused. The
// icon morphs like a media control (Apple's SF Symbols "replace": the old glyph
// scales down and blurs out as the new one springs in). Same size, outline
// icons and stroke as its sibling Buttons; both faces share one grid cell, so
// the button keeps the wider one's width: nothing beside it moves when it flips. Pausing confirms first; the request then shows the fill
// spinner only past ui.feedback.spinner_delay (the shared useBusy).
import { Pause, Play } from "lucide-react";
import { motion } from "motion/react";
import { useResource } from "@/api/queries";
import type { Deployment } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { buttonVariants, useBusy } from "@/ui/button";
import { SpinnerFill } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { pauseButtonOf } from "./logic";
import { confirmPause, pause, resumeNow } from "./ops";

export function PauseButton({ d }: { d: Deployment }) {
  const r = useResource(d.environmentId, d.resourceId);
  const b = pauseButtonOf(d, r);
  const { busy, spinning, track } = useBusy();
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  if (!b) return null;
  const resume = b.mode === "resume";
  const click = async () => {
    if (busy) return;
    if (resume) return void track(resumeNow(d.environmentId, d.resourceId));
    // The confirm isn't the request: the spinner starts only once it is sent.
    if (await confirmPause(d.environmentId, d.resourceId)) void track(pause(d.environmentId, d.resourceId));
  };
  return (
    <Tip content={b.disabled || undefined}>
      <span>
        <button
          type="button"
          disabled={!!b.disabled}
          aria-busy={busy || undefined}
          aria-label={resume ? "Resume" : "Pause"}
          onClick={() => void click()}
          className={cn(buttonVariants({ size: "sm" }), resume && !b.disabled && "text-paused shadow-[0_1px_0_#ffffff0d_inset,0_0_0_1px_color-mix(in_oklab,var(--color-paused)_45%,transparent)]")}
        >
          {/* Both faces (icon + label) share one grid cell, each centred: the button is as wide as "Resume", "Pause" sits centred in it, and the flip never shifts the row. */}
          <span className={cn("grid gap-[inherit] transition-[opacity,filter,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out", spinning && "scale-95 opacity-0 blur-[2px]")}>
            {(["pause", "resume"] as const).map((m) => {
              const on = m === b.mode;
              const Icon = m === "resume" ? Play : Pause;
              return (
                <span key={m} aria-hidden className="col-start-1 row-start-1 inline-flex items-center justify-center gap-[inherit]">
                  <motion.span
                    className="grid place-items-center"
                    initial={false}
                    animate={on ? { scale: 1, opacity: 1, filter: "blur(0px)", rotate: 0 } : { scale: 0.4, opacity: 0, filter: reduce ? "blur(0px)" : "blur(3px)", rotate: reduce ? 0 : -45 }}
                    transition={bouncy}
                  >
                    <Icon aria-hidden strokeWidth={1.9} />
                  </motion.span>
                  <motion.span initial={false} animate={{ opacity: on ? 1 : 0, y: reduce || on ? 0 : m === "resume" ? 4 : -4 }} transition={bouncy}>
                    {m === "resume" ? "Resume" : "Pause"}
                  </motion.span>
                </span>
              );
            })}
          </span>
          <span aria-hidden className={cn("pointer-events-none absolute inset-0 grid place-items-center transition-[opacity,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out", spinning ? "scale-100 opacity-100" : "scale-75 opacity-0")}>
            {spinning && <SpinnerFill size={14} />}
          </span>
        </button>
      </span>
    </Tip>
  );
}
