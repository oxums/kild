// /p/$projectId/errors (D375): every error of the project's services, each once.
// Filters and the opened one are in the address, so a link shows the same.
import { useEffect } from "react";
import { setAppContext } from "@/app/context";
import { errorsRoute } from "@/app/router";
import { MetricsTabs } from "@/screens/MetricsTabs";
import { useProjectEnv } from "@/traces/parts";
import { IssueList } from "./IssueList";

export function ErrorsPage() {
  const { projectId } = errorsRoute.useParams();
  const search = errorsRoute.useSearch();
  const navigate = errorsRoute.useNavigate();
  const { envs, resources } = useProjectEnv(projectId, search.env);
  useEffect(() => setAppContext({ projectId, envId: search.env, view: "metrics", selection: [] }), [projectId, search.env]); // a section of Metrics
  return (
    // Same frame and header as the Metrics page, so switching sections moves nothing.
    <div className="flex h-full flex-col px-2 pt-5 pb-2 max-[800px]:max-w-[calc(100vw-2.5rem)]">
      <header className="flex shrink-0 flex-wrap items-center justify-between gap-x-4 gap-y-3 pb-5">
        <h1 className="font-display text-2xl font-semibold">Metrics</h1>
        {/* On a phone the sections scroll by themselves, not the page. */}
        <div className="-m-1 max-w-[calc(100%+8px)] overflow-x-auto p-1 whitespace-nowrap [scrollbar-width:none]">
          <MetricsTabs projectId={projectId} envId={search.env} value="errors" />
        </div>
      </header>
      <IssueList projectId={projectId} search={search} page={{ envs, resources }} onSearch={(patch, replace) => void navigate({ search: (s) => ({ ...s, ...patch }), replace })} />
    </div>
  );
}
