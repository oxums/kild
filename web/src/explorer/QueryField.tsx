// The explorer's query editor as a form field: highlighted, autocompleted and
// checked as you type, with the spark button that writes the query from plain
// words (monitor and dashboard panel editors). Nothing runs here: the form's
// own preview, if it has one, does.
import { cn } from "@/lib/cn";
import { QueryBar } from "./QueryBar";
import { useQlSchema, useQueryCheck } from "./queries";

export function QueryField({ projectId, envId, value, onChange, services, placeholder = "http rollup histogram(total_duration) | p95" }: { projectId: string; envId?: string; value: string; onChange(v: string): void; services?: string[]; placeholder?: string }) {
  const { data: schema } = useQlSchema();
  const check = useQueryCheck(projectId, envId, value);
  const diags = check.data ?? [];
  return (
    <div className="flex flex-col gap-1">
      <QueryBar value={value} onChange={onChange} onRun={() => undefined} canRun={false} diagnostics={diags} schema={schema} services={services} projectId={projectId} envId={envId} placeholder={placeholder} />
      {diags[0] && (
        <p className={cn("text-2xs text-pretty", diags[0].severity === "error" ? "text-danger" : "text-[var(--color-warning)]")}>
          {diags[0].message}. {diags[0].fix}
        </p>
      )}
    </div>
  );
}
