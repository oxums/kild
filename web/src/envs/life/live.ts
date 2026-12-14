// Live events → envlife caches. env.<id>: envs.lifetime.updated,
// envs.sleep.updated (the record), plus deployment changes that move the
// sleeping count; project.<id>: envs.branch.updated.
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { useTopic } from "@/live/LiveProvider";
import { lifeKeys } from "./api";

export function applyLifeEvent(qc: QueryClient, ev: Event): boolean {
  const [scope, id] = ev.topic.split(".", 2);
  if (!id) return false;
  switch (ev.kind) {
    case "envs.lifetime.updated":
      void qc.invalidateQueries({ queryKey: lifeKeys.lifetime(id) });
      return true;
    case "envs.sleep.updated":
      void qc.invalidateQueries({ queryKey: lifeKeys.sleep(id) });
      return true;
    case "envs.branch.updated":
      if (scope === "project")
        void qc.invalidateQueries({ queryKey: lifeKeys.branching(id) });
      return true;
    case "revision.created":
      void qc.invalidateQueries({ queryKey: lifeKeys.history(id) });
      return false; // others react too
  }
  if (scope === "env" && ev.kind.startsWith("deployment."))
    void qc.invalidateQueries({ queryKey: lifeKeys.sleep(id) });
  return false;
}

/** Keeps the open environment's lifetime, schedule and history live while mounted. */
export function useLifeLive(
  projectId: string | undefined,
  envId: string | undefined,
) {
  const qc = useQueryClient();
  const on = (ev: Event) => void applyLifeEvent(qc, ev);
  useTopic(envId ? `env.${envId}` : null, on);
  useTopic(projectId ? `project.${projectId}` : null, on);
}
