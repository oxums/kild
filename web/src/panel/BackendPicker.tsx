// Settings › Deploy › Container backend (D136): which container backend
// instance runs this service, or Default. A macOS-style pop-up button (Apple
// HIG "Pop-up buttons": one mutually exclusive choice, showing its default)
// over the house Select. Backends that can't run it stay listed, disabled, with
// why and how to fix it (Smashing Magazine, "Hidden vs. Disabled in UX", 2024:
// disable what is relevant but unavailable, and say why). Part of the tab's
// draft: it counts as a change, reverts with Revert, stages with Stage.
//
// No layout shift: while the choices load, the same two-line trigger shows the
// current value; the line under it is one reserved row (truncated, the full
// text in its title and tooltip), swapped with a spring.
import { useQuery } from "@tanstack/react-query";
import { AlertTriangle, Box, Container, Cpu, FlaskConical, HardDrive, Layers, Monitor, ShieldCheck, ShipWheel, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { backendsQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { FieldTitle } from "@/ui/input";
import { Select } from "@/ui/select";
import type { BackendChoices } from "@/api/types";
import { confirm } from "@/ui/confirm";
import { backendRows, backendStatus, DEFAULT, driverRows, effective, type BackendRow } from "./backend-logic";
import { CopyButton } from "./CopyButton";
import { errorText } from "./ops";

const ICONS: Record<string, LucideIcon> = { "c/container": Box, "c/gvisor": ShieldCheck, "c/microvm": Cpu, "c/docker": Container, "c/kubernetes": ShipWheel, "c/kvm": Monitor, "c/fake": FlaskConical };
export const backendIcon = (component?: string): LucideIcon => (component && ICONS[component]) || Box;

/** Switching to a backend with consequences (its warnings: volume data that stays behind) asks first. */
export async function confirmBackend(c: BackendChoices | undefined, value: string): Promise<boolean> {
  const o = c?.options.find((x) => x.id === effective(c, value));
  if (!o?.warnings.length) return true;
  return confirm({ title: `Run it on ${o.name}?`, body: o.warnings.join("\n\n"), confirmLabel: `Switch to ${o.name}` });
}

/** Another volume driver than the one the data is with starts the service on empty volumes: say so first. */
export async function confirmDriver(row: BackendRow | undefined): Promise<boolean> {
  if (!row?.warnings.length) return true;
  return confirm({ title: `Keep its volumes with ${row.label}?`, body: row.warnings.join("\n\n"), confirmLabel: "Switch the volume driver" });
}

const HINT =
  "The container backend instance its deployments run on. Default follows the environment's binding, deploy.instance.c, then the instance marked default. Switching redeploys it; volumes, logs, the shell and files follow.";

export function BackendPicker({ resourceId, value, saved, onChange }: { resourceId: string; value: string; saved: string; onChange: (v: string) => void }) {
  const q = useQuery(backendsQuery(resourceId));
  const rows = backendRows(q.data, saved === DEFAULT ? "" : saved);
  const status = q.isError ? { text: `Couldn't load the backends: ${errorText(q.error)}`, tone: "danger" as const } : backendStatus(q.data, value, saved);
  return (
    <div className="mb-3 flex flex-col gap-1.5">
      <FieldTitle label="Container backend" hint={HINT} className="text-xs font-medium text-fg-muted" />
      <Select
        aria-label="Container backend"
        value={value}
        onChange={(v) => void confirmBackend(q.data, v).then((ok) => ok && onChange(v))}
        disabled={!q.data}
        items={rows.map((r) => {
          const Icon = r.value === DEFAULT && !r.component ? Layers : backendIcon(r.component);
          return {
            value: r.value,
            label: r.label,
            description: r.description,
            icon: <Icon size={14} />,
            disabled: r.disabled,
            ...(r.badge ? { badge: r.badge, badgeTone: "accent" as const } : r.warnings.length && !r.disabled ? { badge: "read first", badgeTone: "warn" as const } : {}),
          };
        })}
      />
      <div className="flex items-center gap-1">
        <StatusLine {...status} />
        {q.data?.kubectl && <CopyButton text={q.data.kubectl} what="the command that opens a shell in it" label="Open in kubectl" className="-my-1" />}
      </div>
    </div>
  );
}

/** One reserved row under a picker, its words swapped with a spring: nothing below moves. */
function StatusLine({ text, tone }: { text: string; tone: "muted" | "warn" | "danger" }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <div className="relative h-4 min-w-0 flex-1 overflow-hidden text-2xs leading-4" aria-live="polite">
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={text}
          initial={{ opacity: 0, y: reduce ? 0 : 6 }}
          animate={{ opacity: 1, y: 0 }}
          exit={{ opacity: 0, y: reduce ? 0 : -6, transition: { duration: 0.1 } }}
          transition={spring}
          title={text}
          className={cn("absolute inset-0 flex items-center gap-1 truncate", { muted: "text-fg-subtle", warn: "text-warning", danger: "text-danger" }[tone])}
        >
          {tone !== "muted" && <AlertTriangle size={11} className="shrink-0" aria-hidden />}
          <span className="truncate">{text}</span>
        </motion.span>
      </AnimatePresence>
    </div>
  );
}

const DRIVER_HINT =
  "Where the volumes of this service are kept. Default is the driver that fits its container backend. Another driver does not take the data along: back the volumes up first, and restore them after the switch.";

/** Settings › Deploy › Volume driver, for a service with volumes, on the backend picked above it. */
export function DriverPicker({ resourceId, backend, value, saved, onChange }: { resourceId: string; backend: string; value: string; saved: string; onChange: (v: string) => void }) {
  const q = useQuery(backendsQuery(resourceId));
  const rows = driverRows(q.data, backend, saved === DEFAULT ? "" : saved);
  const cur = rows.find((r) => r.value === value);
  const spring = useSpring("snappy");
  const warned = value !== saved && !!cur?.warnings.length;
  const picks = !!q.data && rows.length > 1; // not until it is known: a backend that keeps volumes itself has none
  return (
    <AnimatePresence initial={!q.data}>
      {picks && (
        <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mx-1 overflow-hidden px-1">
          <div className="mb-3 flex flex-col gap-1.5">
            <FieldTitle label="Volume driver" hint={DRIVER_HINT} className="text-xs font-medium text-fg-muted" />
            <Select
              aria-label="Volume driver"
              value={value}
              onChange={(v) => void confirmDriver(rows.find((r) => r.value === v)).then((ok) => ok && onChange(v))}
              items={rows.map((r) => ({
                value: r.value,
                label: r.label,
                description: r.description,
                icon: <HardDrive size={14} />,
                disabled: r.disabled,
                ...(r.badge ? { badge: r.badge, badgeTone: "accent" as const } : r.warnings.length && !r.disabled ? { badge: "read first", badgeTone: "warn" as const } : {}),
              }))}
            />
            <StatusLine
              text={warned ? cur!.warnings.join(" ") : value !== saved ? "Used from the next deploy." : "Keeps the volumes of this service."}
              tone={warned ? "warn" : "muted"}
            />
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}
