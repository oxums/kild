// Spring presets from settings (ui.motion.*). Apple-style {duration, bounce}
// springs (https://developer.apple.com/videos/play/wwdc2023/10158/), scaled by
// ui.motion.speed and flattened when the user prefers reduced motion.
import { useReducedMotion, type Transition } from "motion/react";
import { getSetting, useSetting } from "@/settings/store";

export type SpringName = "snappy" | "bouncy" | "gentle";

const keys = {
  snappy: ["ui.motion.snappy.duration", "ui.motion.snappy.bounce"],
  bouncy: ["ui.motion.bouncy.duration", "ui.motion.bouncy.bounce"],
  gentle: ["ui.motion.gentle.duration", "ui.motion.gentle.bounce"],
} as const;

export function reduceMotion(systemReduce: boolean | null, mode = getSetting("ui.motion.reduce")): boolean {
  return mode === "always" || (mode === "system" && !!systemReduce);
}

function transition(duration: number, bounce: number, speed: number, reduce: boolean): Transition {
  if (reduce) return { type: "tween", duration: 0.15 / speed, ease: "easeOut" };
  return { type: "spring", duration: duration / speed, bounce };
}

/** The named preset as settings are now (for imperative animations; components use useSpring). */
export function springOf(name: SpringName, reduce = false): Transition {
  const [d, b] = keys[name];
  return transition(getSetting(d), getSetting(b), getSetting("ui.motion.speed"), reduce);
}

/** A Motion transition for the named preset that follows settings live. */
export function useSpring(name: SpringName): Transition {
  const [d, b] = keys[name];
  const duration = useSetting(d);
  const bounce = useSetting(b);
  const speed = useSetting("ui.motion.speed");
  return transition(duration, bounce, speed, useReduce());
}

/** True when movement should be replaced by fades. */
export function useReduce(): boolean {
  const mode = useSetting("ui.motion.reduce");
  return reduceMotion(useReducedMotion(), mode);
}
