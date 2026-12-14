// The cron part of the monitor editor: which job (a Kild cron service, or a
// heartbeat: anything that calls a ping URL), when it runs, how late is late
// (grace), how long is too long, and which problems alert. Saved heartbeats
// show their ping URL with copy, a curl line and rotate. Grace and ping
// semantics follow Healthchecks.io; per-problem alerting follows Cronitor.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";
import { useState } from "react";
import type { Resource } from "@/api/types";
import { explainCron } from "@/forms/cron";
import { cn } from "@/lib/cn";
import { fmtSeconds, parseSeconds } from "@/monitors/logic";
import type { MonitorInput } from "@/monitors/types";
import { CopyButton } from "@/panel/CopyButton";
import { isCron } from "@/panel/runtime/logic";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { toast } from "@/ui/toast";
import { errText } from "@/traces/http";
import { cronmonApi, PROBLEM_HINT, PROBLEM_LABEL, pingUrlOf } from "./api";
import { cronErrors, PROBLEMS } from "./logic";

type Cron = NonNullable<MonitorInput["cron"]>;

export function CronFields({
  projectId,
  monitorId,
  d,
  set,
  resources,
  touched,
}: {
  projectId: string;
  monitorId: string | null;
  d: MonitorInput;
  set: (p: Partial<MonitorInput>) => void;
  resources: Resource[];
  touched: boolean;
}) {
  const c: Cron = d.cron ?? { source: "service" };
  const put = (p: Partial<Cron>) => set({ cron: { ...c, ...p } });
  const [mode, setMode] = useState<"schedule" | "period">(
    c.periodSeconds && !c.schedule ? "period" : "schedule",
  );
  const [raw, setRaw] = useState(() => ({
    period: fmtSeconds(c.periodSeconds),
    grace: fmtSeconds(c.graceSeconds),
    max: fmtSeconds(c.maxRuntimeSeconds),
  }));
  const dur = (
    k: "period" | "grace" | "max",
    field: "periodSeconds" | "graceSeconds" | "maxRuntimeSeconds",
  ) => ({
    value: raw[k],
    onChange: (e: { target: { value: string } }) => {
      setRaw((r) => ({ ...r, [k]: e.target.value }));
      put({ [field]: parseSeconds(e.target.value) });
    },
  });
  const errs = touched ? cronErrors(d) : {};
  const explained = c.schedule
    ? explainCron(c.schedule.replace(/^CRON_TZ=\S+\s+/, ""))
    : null;
  const alertOn = c.alertOn?.length ? c.alertOn : PROBLEMS;
  const crons = resources.filter(isCron);

  return (
    <>
      <Field label="Job">
        <Segmented
          aria-label="Job source"
          size="sm"
          value={c.source}
          onChange={(source) => put({ source })}
          items={[
            { value: "service", label: "A Kild cron service" },
            { value: "heartbeat", label: "Heartbeat (ping URL)" },
          ]}
        />
      </Field>
      {c.source === "service" ? (
        <Field
          label="Cron service"
          error={errs.serviceId}
          hint={
            crons.length
              ? "Its schedule and runs come from the service"
              : "No service has a schedule yet: set one in a service's Settings › Schedule"
          }
        >
          <Select
            aria-label="Cron service"
            value={d.serviceId ?? ""}
            onChange={(v) => set({ serviceId: v || undefined })}
            items={[
              { value: "", label: "Pick a service" },
              ...crons.map((r) => ({ value: r.id, label: r.name })),
            ]}
          />
        </Field>
      ) : (
        <>
          <Field
            label="Runs"
            error={errs.cron}
            hint={
              mode === "schedule"
                ? explained
                  ? explained.text
                  : "Five cron fields or @daily; prefix CRON_TZ=Europe/Rome for a time zone"
                : "The job pings at least this often"
            }
          >
            <div className="flex gap-2">
              <Segmented
                aria-label="Schedule kind"
                size="sm"
                value={mode}
                onChange={(m) => {
                  setMode(m);
                  put(
                    m === "schedule"
                      ? { periodSeconds: undefined }
                      : { schedule: undefined },
                  );
                }}
                items={[
                  { value: "schedule", label: "On a schedule" },
                  { value: "period", label: "Every" },
                ]}
              />
              {mode === "schedule" ? (
                <Input
                  aria-label="Schedule"
                  mono
                  className="flex-1"
                  value={c.schedule ?? ""}
                  onChange={(e) =>
                    put({ schedule: e.target.value || undefined })
                  }
                  placeholder="0 3 * * *"
                  spellCheck={false}
                />
              ) : (
                <Input
                  aria-label="Period"
                  mono
                  className="flex-1"
                  placeholder="1h"
                  {...dur("period", "periodSeconds")}
                />
              )}
            </div>
          </Field>
        </>
      )}
      <div className="grid grid-cols-3 gap-2">
        <Field
          label="Grace"
          htmlFor="cm-grace"
          hint="Empty: cronmon.default_grace"
        >
          <Input
            id="cm-grace"
            mono
            placeholder="5m"
            {...dur("grace", "graceSeconds")}
          />
        </Field>
        <Field
          label="Max runtime"
          htmlFor="cm-max"
          hint={
            c.source === "service"
              ? "Empty: its run timeout"
              : "Empty: no limit"
          }
        >
          <Input
            id="cm-max"
            mono
            placeholder="30m"
            {...dur("max", "maxRuntimeSeconds")}
          />
        </Field>
        <Field
          label="Unusual at ×"
          htmlFor="cm-unusual"
          hint="Of the median run; empty: default"
        >
          <Input
            id="cm-unusual"
            mono
            inputMode="decimal"
            placeholder="2"
            value={c.unusualFactor ?? ""}
            onChange={(e) =>
              put({
                unusualFactor:
                  e.target.value === "" ? undefined : Number(e.target.value),
              })
            }
          />
        </Field>
      </div>
      <Field label="Alert when a run is">
        <div className="flex flex-wrap gap-1.5">
          {PROBLEMS.map((p) => {
            const on = alertOn.includes(p);
            const next = on ? alertOn.filter((x) => x !== p) : [...alertOn, p];
            return (
              <button
                key={p}
                type="button"
                aria-pressed={on}
                title={PROBLEM_HINT[p]}
                disabled={on && alertOn.length === 1}
                onClick={() =>
                  put({
                    alertOn: next.length === PROBLEMS.length ? undefined : next,
                  })
                }
                className={cn(
                  "h-6 rounded-full px-2.5 text-2xs font-medium outline-none k-ring transition-[background-color,color,transform] duration-[calc(150ms*var(--k-dur,1))] active:scale-[0.96] disabled:cursor-not-allowed",
                  on
                    ? "bg-accent/14 text-accent"
                    : "bg-tint/[0.05] text-fg-subtle hover:text-fg-muted",
                )}
              >
                {PROBLEM_LABEL[p]}
              </button>
            );
          })}
        </div>
      </Field>
      {c.source === "heartbeat" && (
        <PingUrl projectId={projectId} monitorId={monitorId} />
      )}
    </>
  );
}

function PingUrl({
  projectId,
  monitorId,
}: {
  projectId: string;
  monitorId: string | null;
}) {
  const qc = useQueryClient();
  const key = ["cronmon", "monitor", projectId, monitorId] as const;
  const { data, error } = useQuery({
    queryKey: key,
    queryFn: () => cronmonApi.get(projectId, monitorId!),
    enabled: !!monitorId,
  });
  if (!monitorId)
    return (
      <p className="mb-1 text-2xs text-fg-subtle">
        Create the monitor to get its ping URL.
      </p>
    );
  if (error)
    return (
      <p className="mb-1 text-2xs text-danger">
        Couldn't load the ping URL: {errText(error)}
      </p>
    );
  const url = data ? pingUrlOf(data) : "";
  const curl = `curl -fsS -m 10 --retry 5 ${url}`;
  const rotate = async () => {
    const ok = await confirm({
      title: "Rotate the ping URL?",
      body: "The current URL stops working at once. Update every job that calls it, or its runs will show as missed.",
      confirmLabel: "Rotate",
      danger: true,
    });
    if (!ok) return;
    try {
      qc.setQueryData(key, await cronmonApi.rotate(projectId, monitorId));
      toast({
        tone: "success",
        title: "Ping URL rotated",
        description: "Copy the new one into your job.",
      });
    } catch (err) {
      toast({
        tone: "danger",
        title: "Couldn't rotate the ping URL",
        description: errText(err),
      });
    }
  };
  return (
    <Field
      label="Ping URL"
      hint="Call it when the job ends; add /start when it starts, /fail or /<exit status> when it fails. The request body is kept as the run's output."
    >
      <div className="flex flex-col gap-1.5">
        <div className="flex h-8 items-center gap-1 rounded-sm bg-tint/[0.04] pr-1 pl-2.5">
          <code className="min-w-0 flex-1 truncate font-mono text-[11px] text-fg-muted">
            {url || "…"}
          </code>
          {url && <CopyButton text={url} what="Ping URL" />}
          <Button
            size="sm"
            variant="ghost"
            icon={RefreshCw}
            onClick={rotate}
            aria-label="Rotate the ping URL"
          />
        </div>
        {url && (
          <div className="flex h-8 items-center gap-1 rounded-sm bg-tint/[0.04] pr-1 pl-2.5">
            <code className="min-w-0 flex-1 truncate font-mono text-[11px] text-fg-subtle">
              {curl}
            </code>
            <CopyButton text={curl} what="curl command" />
          </div>
        )}
      </div>
    </Field>
  );
}
