// Environment lifetime (Heroku's stale review apps, Render's
// previews.expireAfterDays): never, after N days, or after N days without
// activity; then sleep (reversible) or delete (typed confirmation, the list of
// what goes, optional final backup). Extend and Expire now sit in the footer.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  CalendarClock,
  Hourglass,
  Infinity as Forever,
  Moon,
  ShieldCheck,
  TimerReset,
  Trash2,
} from "lucide-react";
import { useId, useRef, useState } from "react";
import { useProjects } from "@/api/queries";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { ErrorNote } from "../parts";
import { lifeApi, lifeKeys, type ExpireAction, type LifetimeView } from "./api";
import { DeleteList, Pill, relative, TypeToConfirm, when } from "./parts";

type Mode = "never" | "fixed" | "idle";

const stateWord: Record<
  string,
  { text: string; tone: "warn" | "danger" | "neutral" | "accent" }
> = {
  expired: { text: "Expired · asleep", tone: "neutral" },
  backing_up: { text: "Final backups", tone: "warn" },
  deleting: { text: "Being deleted", tone: "danger" },
  blocked: { text: "Deletion stopped", tone: "danger" },
};

export function LifetimeDialog({
  envId,
  extend,
  open,
  onClose,
}: {
  envId: string;
  extend?: boolean;
  open: boolean;
  onClose: () => void;
}) {
  const { data: projects } = useProjects();
  const env = projects?.environments.find((e) => e.id === envId);
  const qc = useQueryClient();
  const q = useQuery({
    queryKey: lifeKeys.lifetime(envId),
    queryFn: () => lifeApi.lifetime(envId),
    enabled: open,
  });
  const v = q.data;
  const extendBtn = useRef<HTMLButtonElement>(null);

  const [mode, setMode] = useState<Mode>("never");
  const [days, setDays] = useState("7");
  const [action, setAction] = useState<ExpireAction>("sleep");
  const [finalBackup, setFinalBackup] = useState(true);
  const [typed, setTyped] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [loaded, setLoaded] = useState(false);

  const backupId = useId();
  // Fill the form once from the server's view, during render (later live updates leave edits alone).
  if (v && !loaded) {
    const l = v.lifetime;
    if (l && !l.off) {
      setMode(l.mode);
      setDays(String(l.days));
      setAction(l.action);
      setFinalBackup(l.finalBackup);
    } else setDays(String(v.prDefault.days || 7));
    setLoaded(true);
  }

  const n = Number(days);
  const badDays =
    mode !== "never" && (!Number.isInteger(n) || n < 1 || n > 3650)
      ? "Whole days from 1 to 3650."
      : null;
  const deleting = mode !== "never" && action === "delete";
  const name = env?.name ?? "";
  const confirmed = !deleting || typed === name;
  const live = v?.lifetime && !v.lifetime.off ? v.lifetime : undefined;
  const state = live?.state ? stateWord[live.state] : undefined;

  const save = async () => {
    setError(null);
    try {
      const next: LifetimeView =
        mode === "never"
          ? await lifeApi.removeLifetime(envId)
          : await lifeApi.setLifetime(envId, {
              mode,
              days: n,
              action,
              finalBackup: action === "delete" && finalBackup,
              confirm: deleting ? typed : undefined,
            });
      qc.setQueryData(lifeKeys.lifetime(envId), next);
      toast({
        title:
          mode === "never"
            ? `“${name}” never expires`
            : `“${name}” ${action === "sleep" ? "sleeps" : "is deleted"} ${next.deadline ? relative(next.deadline) : ""}`,
        tone: "success",
      });
      onClose();
    } catch (e) {
      setError(errorText(e));
    }
  };

  const doExtend = async () => {
    setError(null);
    try {
      const next = await lifeApi.extend(envId);
      qc.setQueryData(lifeKeys.lifetime(envId), next);
      toast({
        title: `Extended “${name}” by ${v?.extendDays ?? ""} days`,
        description: next.deadline
          ? `Now expires ${when(next.deadline)}.`
          : undefined,
        tone: "success",
      });
      if (extend) onClose();
    } catch (e) {
      setError(errorText(e));
    }
  };

  const expireNow = async () => {
    setError(null);
    try {
      const next = await lifeApi.expireNow(
        envId,
        live?.action === "delete" ? typed : undefined,
      );
      qc.setQueryData(lifeKeys.lifetime(envId), next);
      toast({
        title:
          live?.action === "delete"
            ? `Deleting “${name}”`
            : `“${name}” is going to sleep`,
        tone: "success",
      });
    } catch (e) {
      setError(errorText(e));
    }
  };

  const canExtend = !!live && live.state !== "deleting";
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={`Lifetime of “${name || "environment"}”`}
      description="Temporary environments clean up after themselves: they sleep or go away when their time is up. A warning comes first, with Extend."
      initialFocus={extend ? extendBtn : undefined}
      footer={
        <>
          {canExtend && (
            <Button
              ref={extendBtn}
              variant={extend ? "primary" : "secondary"}
              icon={TimerReset}
              onClick={doExtend}
              className="mr-auto"
            >
              Extend {v?.extendDays} days
            </Button>
          )}
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant={deleting ? "danger" : extend ? "secondary" : "primary"}
            disabled={!v || v.protected || !!badDays || !confirmed}
            onClick={save}
          >
            Save
          </Button>
        </>
      }
    >
      {!v ? (
        <div className="flex flex-col gap-3">
          <Skeleton className="h-14" />
          <Skeleton className="h-8" />
          <Skeleton className="h-8" />
        </div>
      ) : v.protected ? (
        <div className="flex items-start gap-2.5 rounded-md bg-surface-2/60 p-3">
          <ShieldCheck
            size={16}
            className="mt-0.5 shrink-0 text-accent"
            aria-hidden
          />
          <p className="text-pretty text-fg-muted">
            <span className="font-medium text-fg">{name}</span> is protected,
            and protected environments never expire. Turn protection off in
            Environment › Protection first if it should.
          </p>
        </div>
      ) : (
        <div className="flex flex-col gap-3">
          {/* Where it stands now. Fixed height so the form below never jumps as the status loads or changes. */}
          <div className="flex min-h-14 items-center gap-3 rounded-md bg-surface-2/60 px-3 py-2">
            <CalendarClock
              size={18}
              className="shrink-0 text-fg-subtle"
              aria-hidden
            />
            <div className="min-w-0 flex-1">
              {live && v.deadline ? (
                <>
                  <div className="text-fg">
                    {live.state
                      ? live.note
                      : `${live.action === "sleep" ? "Sleeps" : "Deleted"} ${relative(v.deadline)}`}
                    {live.default && (
                      <span className="text-fg-subtle">
                        {" "}
                        · project default for PR environments
                      </span>
                    )}
                  </div>
                  <div className="text-2xs text-fg-subtle tabular-nums">
                    {when(v.deadline)}
                    {v.lastActivity &&
                      ` · last activity ${relative(v.lastActivity)}`}
                  </div>
                </>
              ) : (
                <div className="text-fg-muted">
                  {v.preview && v.prDefault.days === 0
                    ? "Never expires (the project's PR environment default is off)."
                    : "Never expires."}
                </div>
              )}
            </div>
            {state && <Pill tone={state.tone}>{state.text}</Pill>}
          </div>

          <Field label="Expires">
            <Segmented
              aria-label="Lifetime"
              value={mode}
              onChange={setMode}
              items={[
                { value: "never", label: "Never", icon: Forever },
                { value: "fixed", label: "After days", icon: Hourglass },
                {
                  value: "idle",
                  label: "After idle days",
                  icon: CalendarClock,
                },
              ]}
            />
          </Field>
          {/* The rest is always laid out (faded when Never) so switching modes never moves the footer. */}
          <fieldset
            disabled={mode === "never"}
            className="flex flex-col gap-3 transition-opacity duration-[calc(160ms*var(--k-dur,1))] ease-out disabled:opacity-40"
          >
            <div className="grid grid-cols-[120px_1fr] gap-3">
              <Field label="Days" htmlFor="life-days" error={badDays}>
                <Input
                  id="life-days"
                  type="number"
                  min={1}
                  max={3650}
                  inputMode="numeric"
                  value={days}
                  onChange={(e) => setDays(e.target.value)}
                />
              </Field>
              <Field label="Then">
                <Segmented
                  aria-label="On expiry"
                  value={action}
                  onChange={setAction}
                  items={[
                    { value: "sleep", label: "Sleep", icon: Moon },
                    { value: "delete", label: "Delete", icon: Trash2 },
                  ]}
                />
              </Field>
            </div>
            <p className="-mt-3 min-h-[2lh] text-pretty text-fg-muted">
              {mode === "idle"
                ? `Counts from the last deploy, service-to-service traffic or extension. ${action === "sleep" ? "Sleeping keeps volumes and settings; a request or Wake now brings it back." : ""}`
                : action === "sleep"
                  ? "Sleeping keeps volumes and settings; a request or Wake now brings it back."
                  : "Deleting removes the environment and its data for good."}
            </p>
          </fieldset>
          {deleting && (
            <div className="k-rise flex flex-col gap-3">
              <label
                htmlFor={backupId}
                className="flex items-center justify-between gap-3 rounded-md bg-surface-2/60 px-3 py-2"
              >
                <span>
                  <span className="text-fg">Final backup first</span>
                  <span className="block text-2xs text-fg-subtle">
                    Every database and backed-up volume; a failed backup stops
                    the deletion.
                  </span>
                </span>
                <Switch
                  id={backupId}
                  checked={finalBackup}
                  onCheckedChange={setFinalBackup}
                  aria-label="Final backup first"
                />
              </label>
              <DeleteList items={v.deletes} title="Deleted on expiry" />
              <TypeToConfirm
                name={name}
                value={typed}
                onChange={setTyped}
                verb="allow deleting it on expiry"
              />
            </div>
          )}
          {live && live.state !== "deleting" && live.state !== "backing_up" && (
            <div className="flex items-center justify-between gap-3 border-t border-line pt-3 text-2xs text-fg-subtle">
              <span>
                Run the expiry now (
                {live.action === "delete"
                  ? "needs the name typed above with Delete chosen"
                  : "puts it to sleep"}
                ).
              </span>
              <Button
                size="xs"
                variant="ghost"
                disabled={live.action === "delete" && typed !== name}
                onClick={expireNow}
              >
                Expire now
              </Button>
            </div>
          )}
          <ErrorNote text={error} />
        </div>
      )}
    </Dialog>
  );
}
