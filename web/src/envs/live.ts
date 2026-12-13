// Live events → environment and preview caches.
//   env.<id>      change_request.updated (payload: the request), preview.updated
//   project.<id>  preview.updated, preview.deleted (a preview env appears or goes: the projects list too)
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import { qk } from "@/api/queries";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { previewsKey, requestsKey, type ChangeRequest } from "./api";

/** Applies one event. Returns whether it was one of ours. */
export function applyEnvsEvent(qc: QueryClient, ev: Event): boolean {
  switch (ev.kind) {
    case "change_request.updated": {
      const r = ev.payload.case === "json" ? parseJsonBytes<ChangeRequest>(ev.payload.value) : undefined;
      if (!r) return true;
      // The event carries the bare request: merge it into a row we have (keeping author, decider, canDecide);
      // a new request or a decision refetches the server's view, since who may act has changed.
      const key = requestsKey(r.environmentId);
      const list = qc.getQueryData<ChangeRequest[]>(key);
      if (list?.some((x) => x.id === r.id) && r.state === "open") qc.setQueryData(key, list.map((x) => (x.id === r.id ? { ...x, ...r } : x)));
      else void qc.invalidateQueries({ queryKey: key });
      if (r.state === "approved") void qc.invalidateQueries({ queryKey: qk.env(r.environmentId) });
      return true;
    }
    case "preview.updated":
    case "preview.deleted": {
      if (!ev.topic.startsWith("project.")) return true;
      const projectId = ev.topic.slice("project.".length);
      void qc.invalidateQueries({ queryKey: previewsKey(projectId) });
      void qc.invalidateQueries({ queryKey: qk.projects });
      return true;
    }
  }
  return false;
}

/** Keeps change requests of the open environment and previews of the open project live while mounted. */
export function useEnvsLive(projectId: string | undefined, envId: string | undefined) {
  const qc = useQueryClient();
  const on = (ev: Event) => void applyEnvsEvent(qc, ev);
  useTopic(envId ? `env.${envId}` : null, on);
  useTopic(projectId ? `project.${projectId}` : null, on);
}
