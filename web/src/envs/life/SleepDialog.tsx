/* oxlint-disable jsx-a11y/prefer-tag-over-role -- the week preview is a drawing of live spans, not a picture file */
// Sleep schedule (kube-downscaler's "uptime" windows, Okteto's sleep mode):
// the windows when the environment is awake, in one time zone; outside them
// services stop (databases last) and keep their data. A week strip shows the
// result live while editing; per service: exclude, or let a request wake it.
// Wake now / Sleep now act at once.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { AlarmClock, Moon, Plus, Sun, X } from "lucide-react";
import { useId, useMemo, useState } from "react";
import { envQuery, useProjects } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { useNow } from "@/backups/parts";
import { cn } from "@/lib/cn";
import { errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { ErrorNote } from "../parts";
import {
  DAYS,
  lifeApi,
  lifeKeys,
  type Day,
  type SleepInput,
  type Window,
} from "./api";
import { Pill, relative, when } from "./parts";

const applied = (v: EnvironmentView) => {
  const staged = new Set(v.changeset?.changes.filter((c) => c.op === "create").map((c) => c.resourceId));
  return v.resources.filter((r) => !staged.has(r.id));
};

const dayShort: Record<Day, string> = {
  mon: "M",
  tue: "T",
  wed: "W",
  thu: "T",
  fri: "F",
  sat: "S",
  sun: "S",
};
const dayLong: Record<Day, string> = {
  mon: "Monday",
  tue: "Tuesday",
  wed: "Wednesday",
  thu: "Thursday",
  fri: "Friday",
  sat: "Saturday",
  sun: "Sunday",
};

const presets: { label: string; windows: Window[] }[] = [
  {
    label: "Office hours",
    windows: [
      {
        days: ["mon", "tue", "wed", "thu", "fri"],
        wake: "08:00",
        sleep: "20:00",
      },
    ],
  },
  {
    label: "Weekdays",
    windows: [
      {
        days: ["mon", "tue", "wed", "thu", "fri"],
        wake: "00:00",
        sleep: "00:00",
      },
    ],
  },
  {
    label: "Every day 7–23",
    windows: [{ days: [...DAYS], wake: "07:00", sleep: "23:00" }],
  },
];

const zones = (() => {
  try {
    return (
      Intl as unknown as { supportedValuesOf: (k: string) => string[] }
    ).supportedValuesOf("timeZone");
  } catch {
    return ["UTC"];
  }
})();
const zoneItems = ["UTC", ...zones.filter((z) => z !== "UTC")].map((z) => ({
  value: z,
  label: z.replaceAll("_", " "),
}));

const minutes = (hm: string) => {
  const [h, m] = hm.split(":").map(Number);
  return (h || 0) * 60 + (m || 0);
};

/** Awake spans per weekday (minutes), the same rules as the server (core/envs/sleep_schedule.go). */
function weekSpans(windows: Window[]): Record<Day, [number, number][]> {
  const out = Object.fromEntries(
    DAYS.map((d) => [d, [] as [number, number][]]),
  ) as Record<Day, [number, number][]>;
  const next = (d: Day): Day => DAYS[(DAYS.indexOf(d) + 1) % 7] ?? "mon";
  for (const w of windows) {
    const a = minutes(w.wake);
    const b = minutes(w.sleep);
    for (const d of w.days) {
      if (a === b) out[d].push([0, 1440]);
      else if (a < b) out[d].push([a, b]);
      else {
        out[d].push([a, 1440]);
        out[next(d)].push([0, b]);
      }
    }
  }
  return out;
}

export function SleepDialog({
  envId,
  open,
  onClose,
}: {
  envId: string;
  open: boolean;
  onClose: () => void;
}) {
  const { data: projects } = useProjects();
  const env = projects?.environments.find((e) => e.id === envId);
  const qc = useQueryClient();
  const q = useQuery({
    queryKey: lifeKeys.sleep(envId),
    queryFn: () => lifeApi.sleep(envId),
    enabled: open,
  });
  // What the canvas has already, without what is only staged.
  const res = useQuery({ ...envQuery(envId), enabled: open, select: applied });
  const v = q.data;

  const [form, setForm] = useState<SleepInput | null>(null);
  const [error, setError] = useState<string | null>(null);
  const enabledId = useId();
  const now = useNow();
  // Fill the form once from the server's view, during render (later live updates leave edits alone).
  if (v && !form) {
    const s = v.schedule;
    const tz = s.enabled
      ? s.timeZone
      : new Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
    setForm({
      enabled: s.enabled,
      timeZone: tz,
      windows: s.windows,
      exclude: s.exclude,
      wakeOnRequest: s.wakeOnRequest,
    });
  }

  const spans = useMemo(() => weekSpans(form?.windows ?? []), [form?.windows]);
  const runnable = useMemo(
    () =>
      (res.data ?? [])
        .filter(
          (r) =>
            r.kind !== "volume" && r.kind !== "bucket" && r.kind !== "cron" && r.kind !== "vm",
        )
        .sort(
          (a, b) =>
            (a.kind === "database" ? 0 : 1) - (b.kind === "database" ? 0 : 1) ||
            a.name.localeCompare(b.name),
        ),
    [res.data],
  );
  const patch = (p: Partial<SleepInput>) =>
    setForm((f) => (f ? { ...f, ...p } : f));
  const setWindow = (i: number, w: Partial<Window>) =>
    patch({
      windows: form!.windows.map((x, j) => (j === i ? { ...x, ...w } : x)),
    });
  const toggle = (list: string[], id: string, on: boolean) =>
    on ? [...new Set([...list, id])] : list.filter((x) => x !== id);
  const noWindows =
    form?.enabled && form.windows.length === 0
      ? "Add at least one awake window, or the environment would never wake."
      : null;
  const emptyDays = form?.windows.some((w) => w.days.length === 0)
    ? "Every window needs at least one day."
    : null;

  const save = async () => {
    if (!form) return;
    setError(null);
    try {
      const next = await lifeApi.setSleep(envId, form);
      qc.setQueryData(lifeKeys.sleep(envId), next);
      toast({
        title: form.enabled
          ? `Sleep schedule on for “${env?.name}”`
          : `Sleep schedule off for “${env?.name}”`,
        description: next.nextChange
          ? `Next: ${next.awake ? "sleeps" : "wakes"} ${when(next.nextChange)}.`
          : undefined,
        tone: "success",
      });
      onClose();
    } catch (e) {
      setError(errorText(e));
    }
  };

  const act = async (wake: boolean) => {
    setError(null);
    try {
      qc.setQueryData(
        lifeKeys.sleep(envId),
        wake ? await lifeApi.wake(envId) : await lifeApi.sleepNow(envId),
      );
    } catch (e) {
      setError(errorText(e));
    }
  };

  const status = !v ? null : v.schedule.enabled ? (
    <>
      <div className="text-fg">
        {v.schedule.asleep ? "Asleep on schedule" : "Awake"}
        {v.nextChange && (
          <span className="text-fg-muted">
            {" "}
            · {v.awake ? "sleeps" : "wakes"} {relative(v.nextChange)}
          </span>
        )}
      </div>
      <div className="text-2xs text-fg-subtle">
        {v.nextChange && when(v.nextChange)}
        {v.schedule.wakeUntil &&
          Date.parse(v.schedule.wakeUntil) > now &&
          ` · woken until ${when(v.schedule.wakeUntil)}`}
      </div>
    </>
  ) : (
    <div className="text-fg-muted">
      No schedule: it runs all the time
      {v.sleeping ? `, ${v.sleeping} asleep (idle or by hand)` : ""}.
    </div>
  );

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title={`Sleep schedule of “${env?.name ?? "environment"}”`}
      description="Outside its awake windows the environment's services stop and its databases stop last; volumes and data stay. It wakes on time, with Wake now, or on a request where allowed."
      footer={
        <>
          <Button
            variant="secondary"
            icon={Sun}
            onClick={() => act(true)}
            className="mr-0"
          >
            Wake now
          </Button>
          <Button
            variant="ghost"
            icon={Moon}
            onClick={() => act(false)}
            className="mr-auto"
          >
            Sleep now
          </Button>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="primary"
            disabled={!form || !!noWindows || !!emptyDays}
            onClick={save}
          >
            Save
          </Button>
        </>
      }
    >
      {!v || !form ? (
        <div className="flex flex-col gap-3">
          <Skeleton className="h-14" />
          <Skeleton className="h-40" />
        </div>
      ) : (
        <div className="flex flex-col gap-4">
          <div className="flex min-h-14 items-center gap-3 rounded-md bg-surface-2/60 px-3 py-2">
            <AlarmClock
              size={18}
              className="shrink-0 text-fg-subtle"
              aria-hidden
            />
            <div className="min-w-0 flex-1">{status}</div>
            {v.schedule.lastError ? (
              <Pill tone="danger">Failing</Pill>
            ) : v.sleeping > 0 ? (
              <Pill tone="neutral">{v.sleeping} asleep</Pill>
            ) : (
              <Pill tone="live">Running</Pill>
            )}
          </div>
          {v.schedule.lastError && <ErrorNote text={v.schedule.lastError} />}

          <label
            htmlFor={enabledId}
            className="flex items-center justify-between gap-3"
          >
            <span className="text-fg">Sleep on a schedule</span>
            <Switch
              id={enabledId}
              checked={form.enabled}
              onCheckedChange={(enabled) => patch({ enabled })}
              aria-label="Sleep on a schedule"
            />
          </label>

          <fieldset
            disabled={!form.enabled}
            className="flex flex-col gap-4 transition-opacity duration-[calc(160ms*var(--k-dur,1))] ease-out disabled:opacity-40"
          >
            {/* The week at a glance: awake spans in the schedule's zone, updated as you edit. */}
            <div
              className="flex flex-col gap-1"
              aria-label="Week preview"
              role="img"
            >
              {DAYS.map((d) => (
                <div key={d} className="flex items-center gap-2">
                  <span className="w-8 shrink-0 text-2xs text-fg-subtle">
                    {dayLong[d].slice(0, 3)}
                  </span>
                  <div className="relative h-3 flex-1 overflow-hidden rounded-full bg-surface-3">
                    {spans[d].map(([a, b], i) => (
                      <span
                        key={i}
                        className="absolute inset-y-0 rounded-full bg-live/70 transition-[left,width] duration-[calc(260ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.36,0.64,1)]"
                        style={{
                          left: `${(a / 1440) * 100}%`,
                          width: `${((b - a) / 1440) * 100}%`,
                        }}
                      />
                    ))}
                  </div>
                </div>
              ))}
              <div className="ml-10 flex justify-between text-2xs text-fg-subtle tabular-nums">
                {["00", "06", "12", "18", "24"].map((h) => (
                  <span key={h}>{h}</span>
                ))}
              </div>
            </div>

            <div className="flex flex-col gap-2">
              <div className="flex items-center gap-2">
                <span className="text-xs font-medium text-fg-muted">Awake</span>
                <span className="ml-auto text-2xs text-fg-subtle">Presets</span>
                {presets.map((p) => (
                  <Button
                    key={p.label}
                    size="xs"
                    variant="ghost"
                    onClick={() =>
                      patch({
                        windows: p.windows.map((w) => ({
                          ...w,
                          days: [...w.days],
                        })),
                      })
                    }
                  >
                    {p.label}
                  </Button>
                ))}
              </div>
              {form.windows.map((w, i) => (
                <div
                  key={i}
                  className="k-rise flex flex-wrap items-center gap-2 rounded-md bg-surface-2/60 px-2 py-1.5"
                >
                  <fieldset className="flex gap-0.5">
                    <legend className="sr-only">Days</legend>
                    {DAYS.map((d) => {
                      const on = w.days.includes(d);
                      return (
                        <button
                          key={d}
                          type="button"
                          aria-pressed={on}
                          title={dayLong[d]}
                          onClick={() =>
                            setWindow(i, {
                              days: on
                                ? w.days.filter((x) => x !== d)
                                : [...w.days, d],
                            })
                          }
                          className={cn(
                            "k-ring grid size-6 place-items-center rounded-full text-2xs font-medium transition-[background-color,color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-90",
                            on
                              ? "bg-live/20 text-live"
                              : "text-fg-subtle hover:bg-tint/[0.06]",
                          )}
                        >
                          {dayShort[d]}
                        </button>
                      );
                    })}
                  </fieldset>
                  <span className="flex items-center gap-1.5 text-2xs text-fg-subtle">
                    <Sun size={12} aria-hidden />
                    <Input
                      type="time"
                      aria-label="Wakes at"
                      className="w-[104px]"
                      value={w.wake}
                      onChange={(e) => setWindow(i, { wake: e.target.value })}
                    />
                  </span>
                  <span className="flex items-center gap-1.5 text-2xs text-fg-subtle">
                    <Moon size={12} aria-hidden />
                    <Input
                      type="time"
                      aria-label="Sleeps at"
                      className="w-[104px]"
                      value={w.sleep}
                      onChange={(e) => setWindow(i, { sleep: e.target.value })}
                    />
                  </span>
                  <span className="text-2xs text-fg-subtle">
                    {minutes(w.sleep) < minutes(w.wake)
                      ? "until the next day"
                      : w.wake === w.sleep
                        ? "all day"
                        : ""}
                  </span>
                  <IconButton
                    label="Remove window"
                    icon={X}
                    size="icon-sm"
                    className="ml-auto"
                    onClick={() =>
                      patch({ windows: form.windows.filter((_, j) => j !== i) })
                    }
                  />
                </div>
              ))}
              <Button
                size="sm"
                variant="ghost"
                icon={Plus}
                className="self-start"
                onClick={() =>
                  patch({
                    windows: [
                      ...form.windows,
                      {
                        days: ["mon", "tue", "wed", "thu", "fri"],
                        wake: "08:00",
                        sleep: "20:00",
                      },
                    ],
                  })
                }
              >
                Add window
              </Button>
              <ErrorNote text={noWindows ?? emptyDays} />
            </div>

            <Field
              label="Time zone"
              hint="Daylight saving is followed: 08:00 stays 08:00 all year."
            >
              <Select
                aria-label="Time zone"
                value={form.timeZone || "UTC"}
                onChange={(timeZone) => patch({ timeZone })}
                items={zoneItems}
              />
            </Field>

            <div className="flex flex-col gap-1">
              <div className="flex items-center text-xs font-medium text-fg-muted">
                <span className="flex-1">Services</span>
                <span className="w-24 text-center">On schedule</span>
                <span className="w-24 text-center">Wakes on request</span>
              </div>
              {res.isLoading && <Skeleton className="h-16" />}
              {runnable.map((r) => {
                const id = r.id;
                const on = !form.exclude.includes(id);
                return (
                  <div
                    key={id}
                    className="flex min-h-8 items-center rounded-sm px-1 hover:bg-surface-2/60"
                  >
                    <span className="min-w-0 flex-1 truncate">
                      {r.name}{" "}
                      <span className="text-2xs text-fg-subtle">{r.kind}</span>
                    </span>
                    <span className="grid w-24 place-items-center">
                      <Switch
                        checked={on}
                        onCheckedChange={(c) =>
                          patch({ exclude: toggle(form.exclude, id, !c) })
                        }
                        aria-label={`${r.name} follows the schedule`}
                      />
                    </span>
                    <span className="grid w-24 place-items-center">
                      <Switch
                        checked={form.wakeOnRequest.includes(id)}
                        disabled={!on}
                        onCheckedChange={(c) =>
                          patch({
                            wakeOnRequest: toggle(form.wakeOnRequest, id, c),
                          })
                        }
                        aria-label={`A request wakes ${r.name}`}
                      />
                    </span>
                  </div>
                );
              })}
            </div>
          </fieldset>
          <ErrorNote text={error} />
        </div>
      )}
    </Dialog>
  );
}
