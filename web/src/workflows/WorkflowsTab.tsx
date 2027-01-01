// The workflows of one service, in its panel: the page, narrower. Its filters
// are its own and start anew with each service.
import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { envQuery } from "@/api/queries";
import type { Resource } from "@/api/types";
import type { FlowSearch } from "./logic";
import { Workflows } from "./Workflows";

export function WorkflowsTab({ envId, resource }: { envId: string; resource: Resource }) {
  const env = useQuery({ ...envQuery(envId), select: (v) => v.environment }).data;
  const [search, setSearch] = useState<FlowSearch>({});
  if (!env) return null;
  return (
    <div className="flex h-full min-h-96 flex-col">
      <Workflows key={resource.id} projectId={env.projectId} envs={[env]} resource={resource} search={{ ...search, env: envId, service: resource.id }} onSearch={(patch) => setSearch((s) => ({ ...s, ...patch }))} />
    </div>
  );
}
