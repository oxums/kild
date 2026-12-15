// Maintenance mode for one service: a switch (with confirmation: visitors
// get the maintenance page instead of the app), an optional window, the
// addresses that still reach the app, and the Retry-After. Applied on every
// router within a moment, no deploy. Live through router.maintenance.updated.
// Team members get through (D66): a switch that inherits
// router.maintenance.allow_team until set here, and "Open as team member".
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Construction, DoorOpen, Users } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useState } from "react";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import type { Resource } from "@/api/types";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Input } from "@/ui/input";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { routerApi, toMaintenance, type Maintenance, type MaintenanceView, type SettingFrom } from "./api";
import { maintenanceKey as key, openAsTeamMember } from "./teamLink";

const fromLabel: Record<SettingFrom, string> = {
  default: "Kild's default",
  file: "instance.yaml",
  env: "an environment variable",
  instance: "instance settings",
  workspace: "workspace settings",
  project: "project settings",
  environment: "environment settings",
};
const onOff = (v: boolean) => (v ? "on" : "off");

/** datetime-local value ⇄ RFC 3339. */
const toLocal = (iso?: string) => {
  if (!iso) return "";
  const d = new Date(iso);
  return new Date(d.getTime() - d.getTimezoneOffset() * 60_000).toISOString().slice(0, 16);
};
const fromLocal = (v: string) => (v ? new Date(v).toISOString() : undefined);

export function MaintenanceCard({ envId, resource }: { envId: string; resource: Resource }) {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: key(resource.id), queryFn: () => routerApi.maintenance(resource.id) });
  useTopic(envId ? `env.${envId}` : null, (ev: Event) => {
    if (ev.kind !== "router.maintenance.updated" || ev.id !== resource.id || ev.payload.case !== "json") return;
    qc.setQueryData(key(resource.id), parseJsonBytes<MaintenanceView>(ev.payload.value));
  });
  const m = q.data;
  const [form, setForm] = useState<Maintenance>({ enabled: false });
  const [bypass, setBypass] = useState("");
  const [seen, setSeen] = useState<MaintenanceView | undefined>(undefined);
  if (m && m !== seen) {
    setSeen(m);
    setForm(toMaintenance(m));
    setBypass((m.bypass ?? []).join(", "));
  }
  const id = useId();
  const spring = useSpring("snappy");
  const reduce = useReduce();

  const save = async (next: Maintenance) => {
    const turningOn = next.enabled && !m?.enabled;
    if (
      turningOn &&
      !(await confirm({
        title: `Put ${resource.name} into maintenance?`,
        body:
          (next.startsAt ? "From the scheduled start, visitors outside the bypass list get the maintenance page (503) instead of the app." : "Visitors outside the bypass list get the maintenance page (503) instead of the app, starting now.") +
          ((next.allowTeam ?? m?.teamDefault) ? " Team members get through with Open as team member." : ""),
        confirmLabel: "Start maintenance",
        danger: true,
      }))
    )
      return;
    try {
      const v = await routerApi.setMaintenance(resource.id, next, true);
      qc.setQueryData(key(resource.id), v);
      const teamOnly = next.enabled === m?.enabled && next.allowTeam !== m?.allowTeam;
      toast({
        tone: "success",
        title: teamOnly ? (v.teamBypass ? "Team members get through" : "Team members see the maintenance page") : v.active ? "Maintenance is on" : v.enabled ? "Maintenance is scheduled" : "Maintenance is off",
      });
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't change maintenance mode", description: errorText(e) });
    }
  };
  const withBypass = (): Maintenance => ({
    ...form,
    bypass: bypass
      .split(/[,\s]+/)
      .map((s) => s.trim())
      .filter(Boolean),
  });
  const dirty = !!m && JSON.stringify(toMaintenance({ ...withBypass(), enabled: m.enabled, allowTeam: m.allowTeam })) !== JSON.stringify(toMaintenance({ ...m, bypass: m.bypass ?? [] }));
  const inherited = m?.allowTeam === undefined;

  return (
    <section
      aria-labelledby="maint-h"
      className={cn("rounded-[14px] p-3 shadow-[0_0_0_1px_var(--color-line)] transition-colors duration-200", m?.active ? "bg-warning/10 shadow-[0_0_0_1px_var(--color-warning)]" : "bg-surface-2")}
    >
      <div className="flex items-center gap-3">
        <div className={cn("grid size-8 place-items-center rounded-md", m?.active ? "bg-warning/20 text-warning" : "bg-surface-3 text-fg-muted")}>
          <Construction size={16} strokeWidth={1.75} />
        </div>
        <div className="min-w-0 flex-1">
          <h3 id="maint-h" className="text-sm font-semibold">
            Maintenance mode
          </h3>
          <p className="truncate text-xs text-fg-muted">{m?.active ? "On: visitors see the maintenance page" : m?.enabled ? `Scheduled from ${new Date(m.startsAt!).toLocaleString()}` : "Off: requests reach the app"}</p>
        </div>
        <Switch checked={!!m?.enabled} disabled={!m} onCheckedChange={(v) => void save({ ...withBypass(), enabled: v })} aria-label="Maintenance mode" />
      </div>
      <AnimatePresence initial={false}>
        {(form.enabled || dirty || m?.enabled) && (
          <motion.div
            initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
            animate={reduce ? { opacity: 1 } : { height: "auto", opacity: 1 }}
            exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            <div className="mt-3 flex items-center gap-3 rounded-[10px] bg-surface-3/60 px-2.5 py-2">
              <Users size={14} strokeWidth={1.75} className="shrink-0 text-fg-muted" aria-hidden />
              <div className="min-w-0 flex-1">
                <p className="text-xs font-medium">
                  Team members get through
                </p>
                <p className="flex min-w-0 items-center gap-1.5 text-2xs text-fg-muted">
                  {!m ? (
                    "\u00a0"
                  ) : inherited ? (
                    <span className="truncate">
                      Inherited from {fromLabel[m.teamDefaultFrom]}: {onOff(m.teamDefault)}
                    </span>
                  ) : (
                    <>
                      <span className="truncate">Set for this service</span>
                      <button
                        type="button"
                        className="shrink-0 rounded-xs text-accent transition-transform duration-150 ease-out hover:underline active:scale-[0.97]"
                        onClick={() => void save({ ...withBypass(), enabled: m.enabled, allowTeam: undefined })}
                      >
                        Use {fromLabel[m.teamDefaultFrom]} ({onOff(m.teamDefault)})
                      </button>
                    </>
                  )}
                </p>
              </div>
              <Switch
                checked={!!m?.teamBypass}
                disabled={!m}
                onCheckedChange={(v) => void save({ ...withBypass(), enabled: m?.enabled ?? false, allowTeam: v })}
                aria-label="Team members get through"
              />
            </div>
            <div className="grid grid-cols-2 gap-2 pt-3">
              <label htmlFor={`${id}-start`} className="flex flex-col gap-1 text-2xs text-fg-muted">
                Starts (optional)
                <Input id={`${id}-start`} type="datetime-local" value={toLocal(form.startsAt)} onChange={(e) => setForm({ ...form, startsAt: fromLocal(e.target.value) })} />
              </label>
              <label htmlFor={`${id}-end`} className="flex flex-col gap-1 text-2xs text-fg-muted">
                Ends (optional)
                <Input id={`${id}-end`} type="datetime-local" value={toLocal(form.endsAt)} onChange={(e) => setForm({ ...form, endsAt: fromLocal(e.target.value) })} />
              </label>
              <label htmlFor={`${id}-bypass`} className="col-span-2 flex flex-col gap-1 text-2xs text-fg-muted">
                Still reach the app (addresses or ranges)
                <Input id={`${id}-bypass`} value={bypass} onChange={(e) => setBypass(e.target.value)} placeholder="203.0.113.7, 198.51.100.0/24" mono />
              </label>
              <label htmlFor={`${id}-retry`} className="flex flex-col gap-1 text-2xs text-fg-muted">
                Retry-After (seconds)
                <Input id={`${id}-retry`} value={form.retryAfter ?? ""} inputMode="numeric" placeholder="router.maintenance.retry_after" onChange={(e) => setForm({ ...form, retryAfter: Number(e.target.value) || undefined })} />
              </label>
              <label htmlFor={`${id}-why`} className="flex flex-col gap-1 text-2xs text-fg-muted">
                Why (activity and notifications)
                <Input id={`${id}-why`} value={form.message ?? ""} maxLength={500} onChange={(e) => setForm({ ...form, message: e.target.value })} placeholder="Database upgrade" />
              </label>
            </div>
            <div className="flex items-center justify-end gap-2 pt-2">
              <AnimatePresence initial={false}>
                {m?.enabled && m.teamBypass && (
                  <motion.div
                    key="open"
                    initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.95, filter: "blur(2px)" }}
                    animate={reduce ? { opacity: 1 } : { opacity: 1, scale: 1, filter: "blur(0px)" }}
                    exit={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.95, filter: "blur(2px)" }}
                    transition={spring}
                    className="mr-auto origin-left"
                  >
                    <Button
                      size="sm"
                      icon={DoorOpen}
                      onClick={() => openAsTeamMember(resource.id)}
                      title={m.active ? "Opens the app in a new tab past the maintenance page; this browser keeps getting through for router.maintenance.bypass_ttl" : "Works once the scheduled maintenance starts"}
                    >
                      Open as team member
                    </Button>
                  </motion.div>
                )}
              </AnimatePresence>
              <Button size="sm" variant="primary" disabled={!dirty} onClick={() => save({ ...withBypass(), enabled: m?.enabled ?? false, allowTeam: m?.allowTeam })}>
                Save
              </Button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </section>
  );
}
