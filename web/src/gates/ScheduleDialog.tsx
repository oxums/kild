// Schedule the staged changes of an environment for a set time (a "scheduled
// deploy"): applied by the server's gates.apply job, rebased on whatever changed
// meanwhile or failed with a reason, per the conflict rule.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { CalendarClock } from "lucide-react";
import { useState } from "react";
import { ApiError } from "@/api/api";
import { qk, useChangeset } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { withGroups } from "@/data/ha/delete";
import { ErrorNote } from "@/envs/parts";
import { errorText } from "@/panel/ops";
import { AutocompleteInput } from "@/ui/autocomplete";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Dialog } from "@/ui/dialog";
import { Field, Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { gatesApi, gatesKey, type GatesView } from "./api";
import { fromZoned, localZone, toZoned, when } from "./time";

const ZONES: readonly string[] = (() => {
  try {
    return [
      "UTC",
      ...Intl.supportedValuesOf("timeZone").filter((z) => z !== "UTC"),
    ];
  } catch {
    return ["UTC"];
  }
})();

/** Quick picks, as wall-clock times in the chosen zone. */
function picks(tz: string): { label: string; at: string }[] {
  const now = toZoned(Date.now(), tz);
  const day = (add: number) => {
    const d = new Date(`${now.slice(0, 10)}T12:00:00Z`);
    d.setUTCDate(d.getUTCDate() + add);
    return d.toISOString().slice(0, 10);
  };
  const sat =
    (6 - new Date(`${now.slice(0, 10)}T12:00:00Z`).getUTCDay() + 7) % 7 || 7;
  const inHour = toZoned(Date.now() + 3600_000, tz);
  return [
    { label: "In an hour", at: `${inHour.slice(0, 14)}00` },
    {
      label: "Tonight 22:00",
      at: `${day(now.slice(11) >= "22:00" ? 1 : 0)}T22:00`,
    },
    { label: "Tomorrow 09:00", at: `${day(1)}T09:00` },
    { label: "Saturday 06:00", at: `${day(sat)}T06:00` },
  ];
}

export function ScheduleDialog({
  envId,
  open,
  onClose,
}: {
  envId: string;
  open: boolean;
  onClose: () => void;
}) {
  const draft = useChangeset(envId);
  const gates = useQuery({
    queryKey: gatesKey(envId),
    queryFn: () => gatesApi.get(envId),
    enabled: open,
  });
  const existing = gates.data?.schedules.find(
    (s) => s.state === "scheduled" && s.changesetId === draft?.id,
  );
  const [tz, setTz] = useState(existing?.timeZone || localZone());
  const [at, setAt] = useState(
    existing
      ? toZoned(existing.applyAt, existing.timeZone || "UTC")
      : (picks(localZone())[1]?.at ?? ""),
  );
  const [deploy, setDeploy] = useState(existing?.deploy ?? true);
  const [conflict, setConflict] = useState<"" | "rebase" | "fail">(
    existing?.onConflict ?? "",
  );
  const [message, setMessage] = useState(existing?.message ?? "");
  const [error, setError] = useState<string | null>(null);
  // "Now" for the past-time check; refreshed whenever the time is edited (Date.now is impure during render).
  const [now, setNow] = useState(() => Date.now());
  const qc = useQueryClient();
  const changes = draft?.changes.length ?? 0;
  const instant = fromZoned(at, tz);
  const past = !!instant && instant.getTime() <= now;

  const submit = async (confirmDestructive = false): Promise<void> => {
    setError(null);
    if (!instant)
      return setError(
        "Pick a date and time, and a time zone from the list (for example Europe/Rome or UTC).",
      );
    try {
      const s = await gatesApi.schedule(envId, {
        applyAt: instant.toISOString(),
        timeZone: tz,
        onConflict: conflict || undefined,
        deploy,
        message: message.trim() || undefined,
        confirmDestructive,
      });
      qc.setQueryData<GatesView>(
        gatesKey(envId),
        (v) =>
          v && {
            ...v,
            schedules: [s, ...v.schedules.filter((x) => x.id !== s.id)],
          },
      );
      toast({
        title: existing ? "Rescheduled" : "Changes scheduled",
        description: `They apply ${when(s.applyAt, s.timeZone)}. Keep staging: later changes to this draft go too.`,
        tone: "success",
      });
      onClose();
    } catch (e) {
      if (
        e instanceof ApiError &&
        e.code === "confirmation_required" &&
        !confirmDestructive
      ) {
        const ok = await confirm({
          title: "The changes delete services",
          body: withGroups(`${e.detail ?? ""} Their deployments stop and attached data is gone for good at that time.`, qc.getQueryData<EnvironmentView>(qk.env(envId))),
          confirmLabel: "Schedule anyway",
          danger: true,
        });
        if (ok) return submit(true);
        return;
      }
      setError(errorText(e));
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={existing ? "Reschedule changes" : "Schedule changes"}
      description={
        changes
          ? `${changes} staged ${changes === 1 ? "change" : "changes"} apply at the time you pick.`
          : "Stage changes first: there is nothing in your draft to schedule."
      }
      footer={
        <div className="flex justify-end gap-2">
          <Button size="sm" variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            size="sm"
            variant="primary"
            icon={CalendarClock}
            disabled={!changes || !instant || past}
            onClick={() => submit()}
          >
            {existing ? "Reschedule" : "Schedule"}
          </Button>
        </div>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <div className="flex flex-wrap gap-1.5">
          {picks(tz).map((p) => (
            <button
              key={p.label}
              type="button"
              aria-pressed={p.at === at}
              onClick={() => {
                setAt(p.at);
                setNow(Date.now());
              }}
              className="k-ring h-7 rounded-full bg-surface-3/60 px-2.5 text-xs text-fg-muted transition-[background-color,color,scale] duration-150 ease-out hover:text-fg active:scale-[0.96] aria-pressed:bg-accent/14 aria-pressed:text-accent"
            >
              {p.label}
            </button>
          ))}
        </div>
        <div className="grid grid-cols-2 gap-x-2">
          <Field
            label="When"
            htmlFor="sch-at"
            error={past ? "That time has passed" : undefined}
            hint={
              instant && tz !== localZone()
                ? `${when(instant, localZone())} here`
                : " "
            }
          >
            <Input
              id="sch-at"
              type="datetime-local"
              value={at}
              onChange={(e) => {
                setAt(e.target.value);
                setNow(Date.now());
              }}
            />
          </Field>
          <Field label="Time zone" htmlFor="sch-tz">
            <AutocompleteInput
              id="sch-tz"
              mono
              value={tz}
              items={ZONES}
              onChange={setTz}
              placeholder="UTC"
            />
          </Field>
        </div>
        <div className="flex items-center gap-3">
          <span className="flex-1">
            <span className="block text-[13px] text-fg">
              If someone changes it meanwhile
            </span>
            <span className="block text-2xs text-fg-subtle">
              Rebase applies on top; fail stops and tells you.
            </span>
          </span>
          <Segmented
            size="sm"
            value={conflict || "default"}
            onChange={(v) => setConflict(v === "default" ? "" : v)}
            items={[
              {
                value: "default",
                label: "Default",
                title:
                  "The environment's rule, else gates.schedule.on_conflict",
              },
              { value: "rebase", label: "Rebase" },
              { value: "fail", label: "Fail" },
            ]}
          />
        </div>
        <label htmlFor="sch-deploy" className="flex items-center gap-3">
          <span className="flex-1 text-[13px] text-fg">
            Deploy what changed once applied
          </span>
          <Switch
            id="sch-deploy"
            checked={deploy}
            onCheckedChange={setDeploy}
            aria-label="Deploy once applied"
          />
        </label>
        <Textarea
          value={message}
          maxLength={2000}
          placeholder="What it changes, for the activity feed (optional)"
          onChange={(e) => setMessage(e.target.value)}
          aria-label="Message"
        />
        <ErrorNote text={error} />
      </form>
    </Dialog>
  );
}
