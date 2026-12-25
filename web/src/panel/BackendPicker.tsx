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
import { AlertTriangle, Box, Container, Cpu, FlaskConical, Layers, Monitor, ShieldCheck, ShipWheel, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { backendsQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { FieldTitle } from "@/ui/input";
import { Select } from "@/ui/select";
import type { BackendChoices } from "@/api/types";
import { confirm } from "@/ui/confirm";
import { backendRows, backendStatus, DEFAULT, effective } from "./backend-logic";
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

const HINT =
  "The container backend instance its deployments run on. Default follows the environment's binding, deploy.instance.c, then the instance marked default. Switching redeploys it; volumes, logs, the shell and files follow.";

export function BackendPicker({ resourceId, value, saved, onChange }: { resourceId: string; value: string; saved: string; onChange: (v: string) => void }) {
  const q = useQuery(backendsQuery(resourceId));
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const rows = backendRows(q.data, saved === DEFAULT ? "" : saved);
  const status = q.isError ? { text: `Couldn't load the backends: ${errorText(q.error)}`, tone: "danger" as const } : backendStatus(q.data, value, saved);
  const tone = { muted: "text-fg-subtle", warn: "text-warning", danger: "text-danger" }[status.tone];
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
        <div className="relative h-4 min-w-0 flex-1 overflow-hidden text-2xs leading-4" aria-live="polite">
          <AnimatePresence initial={false} mode="popLayout">
            <motion.span
              key={status.text}
              initial={{ opacity: 0, y: reduce ? 0 : 6 }}
              animate={{ opacity: 1, y: 0 }}
              exit={{ opacity: 0, y: reduce ? 0 : -6, transition: { duration: 0.1 } }}
              transition={spring}
              title={status.text}
              className={cn("absolute inset-0 flex items-center gap-1 truncate", tone)}
            >
              {status.tone !== "muted" && <AlertTriangle size={11} className="shrink-0" aria-hidden />}
              <span className="truncate">{status.text}</span>
            </motion.span>
          </AnimatePresence>
        </div>
        {q.data?.kubectl && <CopyButton text={q.data.kubectl} what="the command that opens a shell in it" label="Open in kubectl" className="-my-1" />}
      </div>
    </div>
  );
}
