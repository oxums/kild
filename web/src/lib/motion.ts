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

export function reduceMotion(systemReduce: boolean | null): boolean {
  const mode = getSetting("ui.motion.reduce");
  return mode === "always" || (mode === "system" && !!systemReduce);
}

export function springOf(name: SpringName, reduce = false): Transition {
  const [d, b] = keys[name];
  const speed = getSetting("ui.motion.speed");
  if (reduce) return { type: "tween", duration: 0.15 / speed, ease: "easeOut" };
  return { type: "spring", duration: getSetting(d) / speed, bounce: getSetting(b) };
}

/** A Motion transition for the named preset that follows settings live. */
export function useSpring(name: SpringName): Transition {
  const [d, b] = keys[name];
  useSetting(d);
  useSetting(b);
  useSetting("ui.motion.speed");
  useSetting("ui.motion.reduce");
  return springOf(name, reduceMotion(useReducedMotion()));
}

/** True when movement should be replaced by fades. */
export function useReduce(): boolean {
  useSetting("ui.motion.reduce");
  return reduceMotion(useReducedMotion());
}
