// What a drain or a removal does, by name (NN/g: a confirmation has to say
// exactly what is about to happen, or people click through it).
import { SettingText } from "@/settings/SettingLink";
import { Truncated } from "@/ui/tooltip";
import type { Plan } from "./logic";

export function PlanBody({ plan }: { plan: Plan }) {
  return (
    <div className="flex flex-col gap-3">
      <p>{plan.lead}</p>
      {plan.groups.length > 0 && (
        <div className="flex max-h-56 flex-col gap-2.5 overflow-y-auto rounded-md bg-surface-2 px-3 py-2.5">
          {plan.groups.map((g) => (
            <section key={g.label} aria-label={g.label}>
              <h3 className="text-2xs font-medium text-fg-muted">
                {g.label} <span className="tabular text-fg-subtle">{g.work.length}</span>
              </h3>
              <ul className="mt-0.5">
                {g.work.map((w) => (
                  <li key={w.kind + w.id} className="flex items-baseline gap-2 text-[13px] leading-5">
                    <Truncated className="min-w-0 text-fg">{w.name}</Truncated>
                    <span className="shrink-0 text-2xs text-fg-subtle">{w.kind}</span>
                  </li>
                ))}
              </ul>
            </section>
          ))}
        </div>
      )}
      <p className="text-xs text-fg-subtle">
        <SettingText text={plan.note} />
      </p>
    </div>
  );
}
