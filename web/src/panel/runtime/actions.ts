// Runtime actions (cron runs, serverless sleep and wake): the palette, the
// service node's menu, the panel header menu and the panel's buttons all run
// these. Imported once by shell/actions.ts.
import { CalendarClock, Moon, Play, Sun } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { cannotRunCron, cannotSleep, cannotWake, isCron } from "./logic";
import { openCronTab, runCronNow, sleepNow, wakeNow } from "./ops";

const envOf = (c: ActionCtx) => c.envId ?? "";
const res = (c: ActionCtx) => (c.targets.length === 1 ? queryClient.getQueryData<EnvironmentView>(qk.env(envOf(c)))?.resources.find((r) => r.id === c.targets[0]) : undefined);
const one = (c: ActionCtx) => (c.targets.length > 1 ? "Select a single service" : false);

registerActions([
  {
    id: "service.runCron",
    title: (c) => (res(c) ? `Run “${res(c)!.name}” now` : "Run cron job now"),
    group: "Service",
    icon: Play,
    keywords: ["cron", "job", "trigger", "schedule", "execute"],
    // The palette lists it for cron jobs only; menus show it disabled with the reason.
    when: (c) => isCron(res(c)),
    disabled: (c) => one(c) || cannotRunCron(res(c)),
    run: (c) => runCronNow(envOf(c), c.targets[0]!),
  },
  {
    id: "service.cronRuns",
    title: (c) => (res(c) ? `Cron runs of “${res(c)!.name}”` : "Cron runs"),
    group: "Service",
    icon: CalendarClock,
    keywords: ["cron", "history", "schedule", "next run"],
    when: (c) => isCron(res(c)),
    disabled: (c) => one(c) || (isCron(res(c)) ? false : "Not a cron job: set a schedule in Settings › Schedule"),
    run: (c) => openCronTab(c.targets[0]!),
  },
  {
    id: "service.sleep",
    title: (c) => (res(c) ? `Sleep “${res(c)!.name}” now` : "Sleep now"),
    group: "Service",
    icon: Moon,
    keywords: ["serverless", "scale to zero", "idle", "stop", "pause"],
    when: (c) => !cannotSleep(res(c)),
    disabled: (c) => one(c) || cannotSleep(res(c)),
    run: (c) => sleepNow(envOf(c), c.targets[0]!),
  },
  {
    id: "service.wake",
    title: (c) => (res(c) ? `Wake “${res(c)!.name}” now` : "Wake now"),
    group: "Service",
    icon: Sun,
    keywords: ["serverless", "start", "cold start", "resume"],
    when: (c) => !cannotWake(res(c)),
    disabled: (c) => one(c) || cannotWake(res(c)),
    run: (c) => wakeNow(envOf(c), c.targets[0]!),
  },
]);
