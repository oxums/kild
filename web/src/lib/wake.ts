// What a sleeping deployment says while it wakes (core/deploy/wake.go, D373): the
// server's message starts with "Waking up: " and the step, or with "Could not wake up: "
// and the reason, and stays asleep for the next request to try again.
import type { ImagePull } from "@/api/types";
import { etaLabel, pullActive, pullSize, pullStatusLabel } from "./pull-format";

export const WAKING = /^waking up/i;
const FAILED = /^could not wake up:\s*/i;

export const isWakingMessage = (state: string | undefined, message: string | undefined) => state === "sleeping" && WAKING.test(message ?? "");

/** Why the last wake failed; undefined when it did not. */
export const wakeFailure = (state: string | undefined, message: string | undefined): string | undefined =>
  state === "sleeping" && FAILED.test(message ?? "") ? message!.replace(FAILED, "").replace(/^./, (c) => c.toUpperCase()) : undefined;

/** The card's and the list's short label for a wake, all of it on a card: "Pulling 42%", "Waiting for room…", "Waking…". */
export function wakeLabel(message: string | undefined, pull: ImagePull | undefined): string {
  if (/pulling/i.test(message ?? "") || pullActive(pull)) return pullStatusLabel(pull) ?? "Pulling…";
  return /machine/i.test(message ?? "") ? "Waiting for room…" : "Waking…";
}

/** The banner's line: what it does now, with how far a pull is. */
export function wakeStep(message: string | undefined, pull: ImagePull | undefined): string {
  if (pullActive(pull) && pull.phase !== "resolving") {
    if (pull.phase === "extracting") return "Unpacking its image.";
    return ["Pulling its image: " + (pull.totalBytes > 0 ? pullSize(pull) : "finding its size"), etaLabel(pull.etaMs)].filter(Boolean).join(" · ");
  }
  const step = (message ?? "").replace(/^waking up:?\s*/i, "");
  if (/pulling/i.test(step)) return "Pulling its image: it was not on this machine.";
  if (/machine/i.test(step)) return "Waiting for a machine that can run it.";
  if (/health/i.test(step)) return "It runs; waiting for its health check.";
  return "Starting; waiting requests are answered next.";
}
