// An old version of a service with workflows stays for the runs that began in it
// (core/deploy/hold.go, D434). Its state is draining all that time, and its step says what it does.
import type { Deployment } from "@/api/types";

const DOES: Record<string, string> = {
  finishing: "finishing its workflow steps",
  held: "asleep for its workflow runs",
  waking: "waking for its workflow runs",
  awake: "awake for its workflow runs",
};

type D = Pick<Deployment, "state" | "step">;

/** What an old version does for its workflow runs; "" when none need it. */
export const keptDetail = (d: D) => (d.state === "draining" && DOES[d.step ?? ""]) || "";

export const isKept = (d: D) => d.step !== "finishing" && keptDetail(d) !== "";
