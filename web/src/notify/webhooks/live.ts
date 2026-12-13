// Live events → webhook caches, patched in place (no polling). Topic
// project.<id>; kinds (core/webhooks/model.go):
//   webhook.delivery.updated  WebhookDeliverySummary → every loaded log it matches
//   webhook.endpoint.updated  Webhook                → the list (health dots, pause state)
//   webhook.endpoint.deleted  subject = webhook id   → gone from the list
// After a reconnect the socket replays missed events; if it can't, the caches
// are refetched (the live client's resync).
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { dropWebhook, putSummary, putWebhook, wk } from "./queries";
import type { Webhook, WebhookDeliverySummary } from "./types";

const json = <T>(ev: Event): T | undefined => (ev.payload.case === "json" ? parseJsonBytes<T>(ev.payload.value) : undefined);

/** Applies one event to the caches; returns whether it was a webhook event. */
export function applyWebhookEvent(qc: QueryClient, projectId: string, ev: Event): boolean {
  switch (ev.kind) {
    case "webhook.delivery.updated": {
      const s = json<WebhookDeliverySummary>(ev);
      if (s) putSummary(qc, s);
      return true;
    }
    case "webhook.endpoint.updated": {
      const w = json<Webhook>(ev);
      if (w) putWebhook(qc, w);
      return true;
    }
    case "webhook.endpoint.deleted":
      dropWebhook(qc, projectId, ev.id);
      return true;
  }
  return false;
}

/** Keeps the project's webhooks and delivery logs live while mounted. */
export function useWebhooksLive(projectId: string) {
  const qc = useQueryClient();
  useTopic(`project.${projectId}`, (ev) => void applyWebhookEvent(qc, projectId, ev));
  // Back from offline: what happened meanwhile may not have been replayed.
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (was.current !== "open" && status === "open" && was.current !== "connecting") void qc.invalidateQueries({ queryKey: wk.all });
    was.current = status;
  }, [status, qc]);
}
