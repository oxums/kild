// "GPUs per replica" in a service's Resources settings (config.gpu, D381).
// SchemaForm draws it for x-ui.widget "gpu". The row is always there, also
// where GPUs are off: then it says so, and who can turn them on.
//
// Research: RunPod lets people choose a GPU that is taken and starts the pod
// once it is free (runpod.io/blog/deploy-when-available-is-now-ga), so a model
// that is full can be chosen and says that the service waits; Hugging Face
// shows each GPU with its memory where it is chosen
// (huggingface.co/docs/inference-endpoints/guides/configuration); Portainer
// hides the setting until GPUs are on somewhere else, and people look for it
// (github.com/portainer/portainer/issues/3143); NN/g on input steppers.
import { useQuery } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { projectsQuery } from "@/api/queries";
import type { JsonSchema } from "@/api/types";
import { DocsLink } from "@/forms/widgets/common";
import { useProjectOf } from "@/images/platforms";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { Stepper } from "@/nodes/Placement";
import { useIsAdmin } from "@/nodes/queries";
import { settingNode } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { useDebounced } from "@/templates/queries";
import { Button } from "@/ui/button";
import { FieldTitle, HintMode } from "@/ui/input";
import { Select } from "@/ui/select";
import type { GpuValue } from "./api";
import { asGpu, choices, fromPick, gpuCount, pickOf, split } from "./logic";
import { allowIn } from "./ops";
import { useGpuOptions } from "./queries";

interface Props {
  schema: JsonSchema;
  value: unknown;
  /** The form's replicas, saved or not. */
  replicas: number;
  envId?: string;
  resourceId?: string;
  readOnly?: boolean;
  onChange(v: GpuValue | undefined): void;
}

export function GpuField({ schema, value, replicas, envId, resourceId, readOnly, onChange }: Props) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const admin = useIsAdmin() === true;
  const project = useProjectOf(envId ?? "") || undefined;
  const name = useQuery({ ...projectsQuery, select: (d) => d.projects.find((p) => p.id === project)?.name }).data ?? "this project";
  const v = asGpu(value);
  const n = gpuCount({ gpu: v });
  const ask = useDebounced(JSON.stringify({ environment: envId, service: resourceId, replicas, count: n, vendor: v.vendor, model: v.model }), useSetting("ui.forms.error_delay"));
  const q = useGpuOptions(project, JSON.parse(ask) as Parameters<typeof useGpuOptions>[1]);
  const o = q.data;
  const most = schema.properties?.count?.maximum ?? 16;
  // Without the right only fewer: what it has goes on until it starts again.
  const max = !o || o.allowed ? most : n;
  const set = (next: GpuValue) => !readOnly && onChange(next.count ? next : undefined);
  const said = o ? split((o.allowed ? o.note : o.why) ?? "") : undefined;
  const waits = !!o?.allowed && n > 0 && o.fit < replicas;
  const docs = schema["x-ui"]?.docs;
  return (
    <div className="flex flex-col gap-1.5 pb-3">
      <FieldTitle
        label="GPUs per replica"
        hint={
          <>
            {settingNode(schema.description)} {docs && <DocsLink href={docs}>Learn more</DocsLink>}
          </>
        }
        className="text-xs font-medium text-fg-muted"
      />
      <div className="flex h-8 items-center gap-2">
        <Stepper label="GPUs per replica" value={n} min={0} max={max} disabled={readOnly || (max === 0 && n === 0)} onChange={(count) => set({ ...v, count })} />
        <AnimatePresence initial={false} mode="popLayout">
          {n > 0 && o?.allowed ? (
            <motion.div key="model" initial={{ opacity: 0, x: reduce ? 0 : -8 }} animate={{ opacity: 1, x: 0 }} exit={{ opacity: 0, x: reduce ? 0 : -8 }} transition={spring} className="min-w-0 flex-1">
              <Select aria-label="Which GPU" oneLine value={pickOf(v, o)} items={choices(o, v)} disabled={readOnly} onChange={(p) => set(fromPick(p, n))} />
            </motion.div>
          ) : (
            o &&
            !o.allowed &&
            admin && (
              <motion.div key="allow" initial={{ opacity: 0, x: reduce ? 0 : -8 }} animate={{ opacity: 1, x: 0 }} exit={{ opacity: 0 }} transition={spring}>
                <Button size="sm" variant="ghost" disabled={readOnly || !project} onClick={() => (project ? allowIn(project, name) : undefined)}>
                  Allow…
                </Button>
              </motion.div>
            )
          )}
        </AnimatePresence>
      </div>
      {/* Its line is kept free, so nothing below moves when there is something to say. */}
      <div aria-live="polite" className="min-h-4 text-2xs leading-4">
        {q.isError && !o ? (
          <span className="text-fg-muted">
            Which GPUs there are is not known right now.{" "}
            <button type="button" onClick={() => void q.refetch()} className="rounded-xs text-fg underline underline-offset-2 outline-none k-ring">
              Try again
            </button>
          </span>
        ) : (
          said?.line && (
            <HintMode value="tip">
              <FieldTitle label={said.line} hint={said.rest} className={cn("block max-w-full", waits || (!o!.allowed && n > 0) ? "text-warning" : "text-fg-subtle")} />
            </HintMode>
          )
        )}
      </div>
    </div>
  );
}
