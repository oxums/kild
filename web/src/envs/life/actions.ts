// envlife actions: history, points in time, lifetime, sleep schedule, sleep now,
// start, branching. One behaviour for the palette, the environment pill's context
// menu and buttons; imported by ../actions.ts. Dialogs load lazily (LifeHost).
import {
  AlarmClock,
  Camera,
  CalendarClock,
  Clock3,
  GitFork,
  Hourglass,
  Moon,
  Play,
  RotateCcw,
  TimerReset,
} from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { Environment } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { serverNow } from "@/live/client";
import { errorText } from "@/panel/ops";
import { toast } from "@/ui/toast";
import type { Run, State } from "../travel/api";
import { canUndo, deniedOf } from "../travel/logic";
import { takePoint } from "../travel/ops";
import { tk } from "../travel/queries";
import { lifeApi, lifeKeys } from "./api";
import { setLifeUi } from "./store";

const envsOf = (projectId?: string) =>
  queryClient
    .getQueryData<{ environments: Environment[] }>(qk.projects)
    ?.environments.filter((e) => e.projectId === projectId) ?? [];
const envOf = (c: ActionCtx) =>
  envsOf(c.projectId).find((e) => e.id === c.envId);
const needEnv = (c: ActionCtx) =>
  envOf(c) ? false : "Open an environment first";
const named = (c: ActionCtx, f: (n: string) => string, plain: string) => {
  const e = envOf(c);
  return e ? f(e.name) : plain;
};

/** The run that can be undone, once the canvas has asked for the runs. */
const undoable = (c: ActionCtx) =>
  queryClient
    .getQueryData<Run[]>(tk.runs(c.envId ?? ""))
    ?.find((r) => canUndo(r, serverNow()));

async function sleepWake(c: ActionCtx, wake: boolean) {
  const e = envOf(c);
  if (!e) return;
  try {
    const v = wake ? await lifeApi.wake(e.id) : await lifeApi.sleepNow(e.id);
    queryClient.setQueryData(lifeKeys.sleep(e.id), v);
    toast({
      title: wake ? `Waking “${e.name}”` : `Putting “${e.name}” to sleep`,
      description: wake
        ? v.schedule.enabled
          ? "Databases first, then services. Its sleep schedule pauses until the time shown in Sleep schedule."
          : "Databases first, then services."
        : "Services stop first, databases last. Each wakes on its next request.",
      tone: "success",
    });
  } catch (err) {
    toast({
      title: wake
        ? "Couldn't wake the environment"
        : "Couldn't put the environment to sleep",
      description: errorText(err),
      tone: "danger",
    });
  }
}

registerActions([
  {
    id: "env.history",
    title: (c) => named(c, (n) => `History of “${n}”…`, "Environment history…"),
    group: "Environment",
    icon: Clock3,
    keywords: [
      "timeline",
      "revisions",
      "time travel",
      "restore",
      "versions",
      "undo",
      "compare",
    ],
    disabled: needEnv,
    run: (c) => setLifeUi({ history: { envId: c.envId! } }),
  },
  {
    id: "env.point",
    title: "Take a point in time",
    group: "Environment",
    icon: Camera,
    keywords: ["snapshot", "backup", "restore point", "checkpoint", "save"],
    disabled: (c) =>
      needEnv(c) ||
      deniedOf(queryClient.getQueryData<State>(tk.state(c.envId!))).take, // where the history was read
    run: (c) => takePoint(c.envId!),
  },
  {
    id: "env.points",
    title: "Points in time…",
    group: "Environment",
    icon: CalendarClock,
    keywords: ["time travel", "go back", "rollback", "restore", "schedule"],
    disabled: needEnv,
    run: (c) => setLifeUi({ history: { envId: c.envId!, list: "points" } }),
  },
  {
    id: "env.undoTravel",
    title: "Undo going back…",
    group: "Environment",
    icon: RotateCcw,
    keywords: ["time travel", "revert", "restore"],
    when: (c) => !!undoable(c),
    run: (c) => {
      const r = undoable(c);
      if (r)
        setLifeUi({
          history: { envId: r.environmentId, run: r.id, ask: "undo" },
        });
    },
  },
  {
    id: "env.lifetime",
    title: (c) =>
      named(c, (n) => `Lifetime of “${n}”…`, "Environment lifetime…"),
    group: "Environment",
    icon: Hourglass,
    keywords: [
      "expire",
      "expiry",
      "ttl",
      "delete after",
      "idle",
      "cleanup",
      "extend",
    ],
    disabled: needEnv,
    run: (c) => setLifeUi({ lifetime: { envId: c.envId! } }),
  },
  {
    id: "env.extend",
    title: "Extend lifetime",
    group: "Environment",
    icon: TimerReset,
    keywords: ["keep", "postpone", "expiry"],
    disabled: needEnv,
    run: (c) => setLifeUi({ lifetime: { envId: c.envId!, extend: true } }),
  },
  {
    id: "env.sleepSchedule",
    title: (c) =>
      named(c, (n) => `Sleep schedule of “${n}”…`, "Sleep schedule…"),
    group: "Environment",
    icon: AlarmClock,
    keywords: [
      "sleep",
      "nights",
      "weekends",
      "office hours",
      "downscale",
      "save",
      "cost",
    ],
    disabled: needEnv,
    run: (c) => setLifeUi({ sleep: { envId: c.envId! } }),
  },
  {
    id: "env.sleepNow",
    title: (c) =>
      named(c, (n) => `Put “${n}” to sleep`, "Put environment to sleep"),
    group: "Environment",
    icon: Moon,
    keywords: ["stop", "pause", "scale to zero"],
    disabled: needEnv,
    run: (c) => void sleepWake(c, false),
  },
  {
    id: "env.wakeNow",
    title: (c) => named(c, (n) => `Start “${n}”`, "Start environment"),
    group: "Environment",
    icon: Play,
    keywords: ["resume", "wake up", "wake now"],
    disabled: needEnv,
    run: (c) => void sleepWake(c, true),
  },
  {
    id: "env.branch",
    title: (c) =>
      named(c, (n) => `Branch databases into “${n}”…`, "Branch databases…"),
    group: "Environment",
    icon: GitFork,
    keywords: ["copy data", "clone database", "branch", "seed", "snapshot"],
    disabled: (c) =>
      needEnv(c) ||
      (envsOf(c.projectId).length < 2
        ? "There is no other environment to copy from"
        : false),
    run: (c) => setLifeUi({ branch: { envId: c.envId! } }),
  },
  {
    id: "project.branching",
    title: "Database branching…",
    group: "Project",
    icon: GitFork,
    keywords: ["pr environments", "preview data", "clone", "copy-on-write"],
    disabled: (c) => (c.projectId ? false : "Open a project first"),
    run: (c) => setLifeUi({ branching: { projectId: c.projectId! } }),
  },
]);
