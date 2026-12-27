// The explorer's query editor as a form field: highlighted, autocompleted and
// checked as you type, with the spark button that writes the query from plain
// words (monitor and dashboard panel editors). Nothing runs here: the form's
// own preview, if it has one, does.
import { useId } from "react";
import { cn } from "@/lib/cn";
import { problemText } from "./api";
import { QueryBar } from "./QueryBar";
import { useQlSchema, useQueryCheck } from "./queries";

export function QueryField({ projectId, envId, value, onChange, services, placeholder = "http rollup histogram(total_duration) | p95" }: { projectId: string; envId?: string; value: string; onChange(v: string): void; services?: string[]; placeholder?: string }) {
  const { data: schema } = useQlSchema();
  const diags = useQueryCheck(projectId, envId, value);
  const d = diags.find((x) => x.severity === "error") ?? diags[0];
  const id = useId();
  return (
    <div className="flex flex-col gap-1">
      <QueryBar value={value} onChange={onChange} onRun={() => undefined} canRun={false} diagnostics={diags} schema={schema} services={services} projectId={projectId} envId={envId} placeholder={placeholder} describedBy={d && id} />
      {/* its line is always there: a query is wrong half of the time it is typed, and the form must not jump each time */}
      <p id={id} className={cn("min-h-4 text-2xs text-pretty first-letter:uppercase", d?.severity === "error" ? "text-danger" : "text-[var(--color-warning)]")}>
        {d && problemText(d)}
      </p>
    </div>
  );
}
