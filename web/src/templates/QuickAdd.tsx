// The Add picker's Database step: the server's quick-add templates (engine
// logos), the version from the template's options, and "Connect to", which
// stages the connection variable on that service in the same step.
import { motion } from "motion/react";
import type { EnvironmentView } from "@/api/types";
import type { Draft } from "@/canvas/add/plan";
import { NodeIcon } from "@/canvas/NodeIcon";
import { whole } from "@/data/ha/parts";
import { Reveal } from "@/forms/widgets/common";
import { PlatformWarning } from "@/images/PlatformNote";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { Field } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { inputDefault, templateIcon, versionInput } from "./logic";
import { quickAdds, useConnectTo } from "./picker";
import { useTemplates } from "./queries";

export function QuickAddForm({ envId, view, draft, set }: { envId: string; view?: EnvironmentView; draft: Draft; set(patch: Partial<Draft>): void }) {
  const spring = useSpring("bouncy");
  const q = useTemplates();
  const list = quickAdds(q.data);
  const t = list.find((x) => x.id === draft.engine) ?? list[0];
  const vi = versionInput(t);
  const version = draft.version || (vi ? inputDefault(vi) : "");
  const connect = useConnectTo(envId, draft, view);
  const clients = whole(view?.resources ?? []).filter((r) => r.kind !== "database" && r.kind !== "volume" && r.kind !== "bucket" && r.kind !== "vm").sort((a, b) => a.name.localeCompare(b.name));
  const cols = Math.max(3, Math.min(6, list.length || 6));
  return (
    <>
      <fieldset className="grid gap-2" style={{ gridTemplateColumns: `repeat(${cols}, minmax(0, 1fr))` }}>
        <legend className="mb-1.5 text-xs font-medium text-fg-muted">Engine</legend>
        {q.isPending
          ? Array.from({ length: 6 }, (_, i) => <Skeleton key={i} className="h-[74px] rounded-md" />)
          : list.map((x) => {
              const on = x.id === t?.id;
              return (
                <label
                  key={x.id}
                  title={x.unavailable?.replaceAll("`", "") ?? x.description}
                  className={cn(
                    "relative flex h-[74px] cursor-default flex-col items-center justify-center gap-1.5 rounded-md px-1 text-xs select-none has-focus-visible:ring-2 has-focus-visible:ring-accent/70",
                    "transition-[background-color,scale,color] duration-150 ease-out active:scale-[0.96]",
                    on ? "text-fg" : "text-fg-muted hover:bg-surface-2",
                  )}
                >
                  <input type="radio" name="k-add-engine" className="sr-only" checked={on} data-back={on ? "" : undefined} onChange={() => set({ engine: x.id, version: "" })} />
                  {on && <motion.span layoutId="k-add-engine" transition={spring} className="absolute inset-0 rounded-md bg-surface-3 shadow-[0_0_0_1px_var(--color-line-strong)]" />}
                  <span className={cn("relative transition-opacity duration-150 ease-out", x.unavailable && !on && "opacity-45")}>
                    <NodeIcon icon={templateIcon(x)} name={x.title} size={26} />
                  </span>
                  <span className="relative w-full truncate text-center">{x.title}</span>
                </label>
              );
            })}
      </fieldset>
      <Reveal show={!!t?.unavailable}>
        <PlatformWarning message={t?.unavailable ?? ""} className="pt-3" />
      </Reveal>
      {q.error && <p className="mt-2 text-xs text-pretty text-danger">{errorText(q.error)}</p>}
      <div className="mt-3 grid grid-cols-2 gap-3">
        <Field label={vi?.title || "Version"} hint={vi?.setting ? "The list is a setting: Settings › Add" : undefined}>
          <Select
            aria-label="Version"
            disabled={!vi}
            value={version}
            items={[...new Set([...(vi?.options ?? []), version].filter(Boolean))].map((v) => ({ value: v, label: `${t?.title ?? ""} ${v}` }))}
            onChange={(v) => set({ version: v })}
            className="w-full"
          />
        </Field>
        <Field label="Connect to" hint={connect ? "Gets its connection URL, which draws the wire" : "Or later: right-click it › Use a database"}>
          <Select
            aria-label="Connect to"
            value={connect}
            items={[
              { value: "", label: "Nothing yet" },
              ...clients.map((r) => ({ value: r.id, label: r.name, icon: <NodeIcon icon={r.icon} name={r.name} size={16} /> })),
            ]}
            onChange={(v) => set({ connectTo: v })}
            className="w-full"
          />
        </Field>
      </div>
    </>
  );
}
