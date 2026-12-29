// The errors of one service, in its panel: the page's list, narrower. Its
// filters are its own and start anew with each service.
import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { envQuery } from "@/api/queries";
import type { Resource } from "@/api/types";
import { IssueList } from "./IssueList";
import type { ErrorsSearch } from "./logic";

export function ErrorsTab({ envId, resource }: { envId: string; resource: Resource }) {
  const env = useQuery({ ...envQuery(envId), select: (v) => v.environment }).data;
  const [search, setSearch] = useState<ErrorsSearch>({});
  if (!env) return null;
  return (
    <div className="flex h-full min-h-96 flex-col">
      <IssueList key={resource.id} projectId={env.projectId} env={env} resource={resource} search={{ ...search, env: envId, service: resource.id }} onSearch={(patch) => setSearch((s) => ({ ...s, ...patch }))} />
    </div>
  );
}
