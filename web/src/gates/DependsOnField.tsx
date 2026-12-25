// "Starts after": the services this one waits for before it deploys and starts
// (Docker Compose depends_on with conditions: service_started, service_healthy,
// service_completed_successfully — https://docs.docker.com/compose/how-tos/startup-order/).
// Edits stage at once, like the icon; the server refuses cycles with the loop named.
import { Link2, Plus, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEnvironmentView } from "@/api/queries";
import type { Dependency, Resource } from "@/api/types";
import { whole } from "@/data/ha/parts";
import { useReduce, useSpring } from "@/lib/motion";
import { stage } from "@/panel/ops";
import { Select } from "@/ui/select";

type DependCondition = NonNullable<Dependency["condition"]> & string;

const CONDITIONS: { value: DependCondition; label: string; hint: string }[] = [
  {
    value: "healthy",
    label: "is healthy",
    hint: "Its health check passes (default)",
  },
  { value: "started", label: "has started", hint: "Its process is running" },
  {
    value: "completed",
    label: "has finished",
    hint: "A one-off job ran to the end, e.g. migrations",
  },
];

const WAITABLE = new Set<Resource["kind"]>([
  "service",
  "database",
  "function",
  "cron",
  "sandbox",
  "vm",
]);

export function DependsOnField({
  envId,
  resource,
}: {
  envId: string;
  resource: Resource;
}) {
  const all = useEnvironmentView(envId).data?.resources ?? [];
  const deps = resource.dependsOn ?? [];
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const others = whole(all).filter(
    (r) => r.id !== resource.id && WAITABLE.has(r.kind),
  );
  const name = (id: string) => all.find((r) => r.id === id)?.name ?? id;
  // Services it already reaches through variables are the likely ones (Railway draws these as wires).
  const suggested = others.filter(
    (r) =>
      resource.references.includes(r.id) &&
      !deps.some((d) => d.service === r.id),
  );
  const rest = others.filter((r) => !deps.some((d) => d.service === r.id));
  const put = (next: Dependency[]) =>
    void stage(envId, resource.id, { dependsOn: next }, "dependency");

  return (
    <div className="mt-4 flex flex-col gap-1.5">
      <div className="flex items-center gap-2">
        <span className="text-xs font-medium text-fg-muted">Starts after</span>
        {rest.length > 0 && (
          <Select<string>
            variant="bare"
            className="ml-auto"
            value={null}
            placeholder="Add…"
            onChange={(id) => put([...deps, { service: id, condition: "" }])}
            items={rest.map((r) => ({
              value: r.id,
              label: r.name,
              hint: resource.references.includes(r.id)
                ? "referenced"
                : undefined,
            }))}
          />
        )}
      </div>
      <ul className="flex flex-col gap-1">
        <AnimatePresence initial={false}>
          {deps.map((d) => (
            <motion.li
              key={d.service}
              layout={!reduce}
              initial={{ opacity: 0, scale: reduce ? 1 : 0.96 }}
              animate={{ opacity: 1, scale: 1 }}
              exit={{
                opacity: 0,
                scale: reduce ? 1 : 0.96,
                transition: { duration: 0.12 },
              }}
              transition={spring}
              className="flex h-8 items-center gap-2 rounded-md bg-surface-2/60 pr-1 pl-2.5 text-[13px]"
            >
              <Link2
                size={13}
                aria-hidden
                className="shrink-0 text-fg-subtle"
              />
              <span className="min-w-0 truncate text-fg">
                {name(d.service)}
              </span>
              <Select<DependCondition>
                variant="bare"
                className="ml-auto h-7 min-w-0 rounded-sm px-2 text-[13px] text-fg-muted"
                value={(d.condition || "healthy") as DependCondition}
                onChange={(condition) =>
                  put(
                    deps.map((x) =>
                      x.service === d.service
                        ? {
                            ...x,
                            condition: condition === "healthy" ? "" : condition,
                          }
                        : x,
                    ),
                  )
                }
                items={CONDITIONS.map((c) => ({
                  value: c.value,
                  label: c.label,
                  description: c.hint,
                }))}
              />
              <button
                type="button"
                aria-label={`Stop waiting for ${name(d.service)}`}
                onClick={() => put(deps.filter((x) => x.service !== d.service))}
                className="k-ring grid size-6 place-items-center rounded-sm text-fg-subtle transition-[background-color,color,scale] duration-150 ease-out hover:bg-surface-3 hover:text-fg active:scale-[0.92]"
              >
                <X size={13} aria-hidden />
              </button>
            </motion.li>
          ))}
        </AnimatePresence>
      </ul>
      {suggested.length > 0 && (
        <div className="flex flex-wrap items-center gap-1.5 text-2xs text-fg-subtle">
          It uses
          {suggested.map((r) => (
            <button
              key={r.id}
              type="button"
              onClick={() => put([...deps, { service: r.id, condition: "" }])}
              className="k-ring inline-flex h-6 items-center gap-1 rounded-full bg-surface-3/60 px-2 text-fg-muted transition-[background-color,color,scale] duration-150 ease-out hover:text-fg active:scale-[0.96]"
            >
              <Plus size={11} aria-hidden /> {r.name}
            </button>
          ))}
        </div>
      )}
      <p className="text-2xs text-fg-subtle">
        {deps.length
          ? "Deploys of this service wait for these."
          : "Nothing: it deploys and starts as soon as it can."}
      </p>
    </div>
  );
}
