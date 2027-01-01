// What clearing the build cache of a service does, before a yes: what is
// deleted, what stays for others and is ignored from then on, and how much
// longer the next build takes.
import type { ReactNode } from "react";
import { bytes, duration } from "@/lib/format";
import { STAYS } from "./layers/ops";
import type { ServiceCacheClear } from "./layers/types";

const word = (n: number, one: string, more = `${one}s`) => `${n} ${n === 1 ? one : more}`;

function Row({ name, size, children }: { name: string; size?: number; children: ReactNode }) {
  return (
    <div className="grid grid-cols-[72px_1fr_auto] gap-x-3 px-3 py-2">
      <dt className="text-fg-subtle">{name}</dt>
      <dd className="min-w-0 text-pretty text-fg">{children}</dd>
      <dd className="font-mono text-2xs leading-[18px] text-fg-muted tabular">{size ? bytes(size) : ""}</dd>
    </div>
  );
}

export function ClearPlan({ p, id, name }: { p: ServiceCacheClear; id: string; name: string }) {
  const l = p.layers;
  const goes = [l.layers && word(l.layers, "layer"), p.savedEntries && word(p.savedEntries, "saved cache")].filter(Boolean).join(" and ");
  const slower = l.slower.find((s) => s.serviceId === id)?.ms;
  const left = l.stays.reduce((n, s) => n + s.bytes, 0);
  return (
    <div className="flex flex-col gap-3 text-xs leading-[18px] whitespace-normal">
      <dl className="divide-y divide-line rounded-md shadow-[inset_0_0_0_1px_var(--color-line)]">
        <Row name="Deleted" size={l.bytes + p.savedBytes}>
          {goes || "Nothing is only its own"}
        </Row>
        {l.stays.length > 0 && (
          <Row name="Ignored" size={left}>
            {l.stays.map((s) => (
              <span key={s.why} className="block">
                {word(s.layers, "layer")}: {STAYS[s.why]}
              </span>
            ))}
          </Row>
        )}
        <Row name="Next build">{slower ? `Starts from nothing, about ${duration(slower)} longer` : "Starts from nothing"}</Row>
      </dl>
      <p className="text-pretty text-fg-muted">{name} then usually keeps a cache of its own and shares nothing with other services. Later builds are fast again.</p>
      {p.machines.length > 0 && <p className="text-pretty text-fg-muted">{p.machines.join(", ")}: deleted there after the next build on that machine.</p>}
      {p.problems.length > 0 && <p className="text-pretty text-warning [overflow-wrap:anywhere]">{p.problems.join(" ")}</p>}
    </div>
  );
}
