// /p/$projectId/workflows (D380): the workflows of the project's services and
// their runs. Filters and the opened run are in the address.
import { useEffect } from "react";
import { setAppContext } from "@/app/context";
import { workflowsRoute } from "@/app/router";
import { MetricsTabs } from "@/screens/MetricsTabs";
import { useProjectEnv } from "@/traces/parts";
import { Workflows } from "./Workflows";

export function WorkflowsPage() {
  const { projectId } = workflowsRoute.useParams();
  const search = workflowsRoute.useSearch();
  const navigate = workflowsRoute.useNavigate();
  const { envs, resources } = useProjectEnv(projectId, search.env);
  useEffect(() => setAppContext({ projectId, envId: search.env, view: "metrics", selection: [] }), [projectId, search.env]); // a section of Metrics
  return (
    // Same frame and header as the Metrics page, so switching sections moves nothing.
    <div className="flex h-full flex-col px-2 pt-5 pb-2 max-[800px]:max-w-[calc(100vw-2.5rem)]">
      <header className="flex shrink-0 flex-wrap items-center justify-between gap-x-4 gap-y-3 pb-5">
        <h1 className="font-display text-2xl font-semibold">Metrics</h1>
        {/* On a phone the sections scroll by themselves, not the page. */}
        <div className="-m-1 max-w-[calc(100%+8px)] overflow-x-auto p-1 whitespace-nowrap [scrollbar-width:none]">
          <MetricsTabs projectId={projectId} envId={search.env} value="workflows" />
        </div>
      </header>
      <Workflows projectId={projectId} envs={envs} resources={resources} search={search} onSearch={(patch, replace) => void navigate({ search: (s) => ({ ...s, ...patch }), replace })} />
    </div>
  );
}
