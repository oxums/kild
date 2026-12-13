// /p/$projectId/webhooks: the project's signed outgoing webhooks. Endpoints
// with their health on the left, the selected one's header and the delivery
// log on the right. Everything is in the URL (?webhook=…&delivery=…&status=…
// &type=…), so the server's notification links and copied links reopen the
// same view. Live over project.<id>; nothing polls.
import { useNavigate } from "@tanstack/react-router";
import { Plus, Webhook as WebhookIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect } from "react";
import { setAppContext } from "@/app/context";
import { MetricsTabs } from "@/screens/MetricsTabs";
import { webhooksRoute } from "@/app/router";
import { useReduce, useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { DeliveryLog } from "./DeliveryLog";
import { PauseDialog, SecretDialog } from "./Dialogs";
import { EditorHost } from "./Editor";
import { EndpointHeader, EndpointList } from "./Endpoints";
import { useWebhooksLive } from "./live";
import type { DeliveryFilter } from "./logic";
import { errText, useWebhooks } from "./queries";
import { openEditor } from "./store";

const QUICK = [
  { label: "Slack channel", preset: { name: "Slack", url: "https://hooks.slack.com/services/", events: ["deployment.live", "deployment.failed", "deployment.crashed"] } },
  { label: "Discord channel", preset: { name: "Discord", url: "https://discord.com/api/webhooks/", events: ["deployment.live", "deployment.failed", "deployment.crashed"] } },
  { label: "My own endpoint", preset: { events: ["*"] } },
];

export function WebhooksPage() {
  const { projectId } = webhooksRoute.useParams();
  const search = webhooksRoute.useSearch();
  const navigate = useNavigate({ from: webhooksRoute.fullPath });
  const list = useWebhooks(projectId);
  const spring = useSpring("gentle");
  const reduce = useReduce();
  useWebhooksLive(projectId);
  useEffect(() => setAppContext({ projectId, view: "metrics", selection: [] }) /* a section of Metrics */, [projectId]);

  const hooks = list.data ?? [];
  const selected = hooks.find((w) => w.id === search.webhook);
  const filter: DeliveryFilter = { status: search.status, eventType: search.type };
  type S = typeof search;
  const go = (patch: Partial<S>) => void navigate({ search: (s: S) => ({ ...s, ...patch }), replace: true });

  return (
    // Same frame and header as the Metrics page, so switching sections moves nothing.
    <div className="flex h-full flex-col px-2 pt-5 pb-2">
      <header className="flex shrink-0 items-center justify-between gap-4 pb-5">
        <h1 className="font-display text-2xl font-semibold">Metrics</h1>
        <div className="flex items-center gap-2">
          <Button size="sm" variant="primary" icon={Plus} onClick={() => openEditor("new")}>
            Add webhook
          </Button>
          <MetricsTabs projectId={projectId} value="webhooks" />
        </div>
      </header>

      {list.error ? (
        <EmptyState icon={WebhookIcon} title="Couldn't load the webhooks" body={errText(list.error)} action={<Button onClick={() => list.refetch()}>Try again</Button>} />
      ) : list.data && !hooks.length ? (
        <EmptyState
          icon={WebhookIcon}
          title="No webhooks yet"
          body="Kild POSTs a signed JSON event (Standard Webhooks) to your URL when deployments, alerts or changes happen, retries failures with backoff and keeps a log of every attempt."
          action={
            <div className="flex flex-wrap justify-center gap-2">
              {QUICK.map((q) => (
                <Button key={q.label} size="sm" onClick={() => openEditor("new", q.preset)}>
                  {q.label}
                </Button>
              ))}
            </div>
          }
        />
      ) : (
        <div className="flex min-h-0 flex-1 gap-4">
          <aside aria-label="Endpoints" className="-mx-1 flex w-[340px] shrink-0 flex-col overflow-y-auto px-1 pb-2">
            {list.data ? (
              <EndpointList
                hooks={hooks}
                selected={selected?.id}
                onSelect={(id) => go({ webhook: id, delivery: undefined })}
                onOpenDelivery={(webhook, delivery) => go({ webhook, delivery, status: undefined, type: undefined })}
              />
            ) : (
              <div className="flex flex-col gap-1" aria-busy aria-label="Loading webhooks">
                {Array.from({ length: 4 }, (_, i) => (
                  <div key={i} className="flex gap-2.5 rounded-md px-2.5 py-2">
                    <Skeleton className="size-6" />
                    <div className="flex flex-1 flex-col gap-1.5">
                      <Skeleton className="h-4 w-32" />
                      <Skeleton className="h-3 w-44" />
                      <Skeleton className="h-4 w-full" />
                    </div>
                  </div>
                ))}
              </div>
            )}
          </aside>
          <main className="flex min-w-0 flex-1 flex-col gap-3">
            <AnimatePresence initial={false} mode="popLayout">
              {selected && (
                <motion.div
                  key={selected.id}
                  initial={reduce ? { opacity: 0 } : { opacity: 0, y: -6, filter: "blur(2px)" }}
                  animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
                  exit={reduce ? { opacity: 0 } : { opacity: 0, y: -6, filter: "blur(2px)", transition: { duration: 0.12 } }}
                  transition={spring}
                  className="shrink-0"
                >
                  <EndpointHeader w={selected} />
                </motion.div>
              )}
            </AnimatePresence>
            {search.webhook && list.data && !selected && (
              <output className="block shrink-0 rounded-md bg-white/[0.04] px-3 py-2 text-xs text-fg-muted">
                That webhook no longer exists (deleted, or in another project). Showing every webhook's deliveries.
              </output>
            )}
            {list.data && (
              <DeliveryLog
                key={selected?.id ?? "all"}
                projectId={projectId}
                webhook={selected}
                hooks={hooks}
                filter={filter}
                onFilter={(f) => go({ status: f.status, type: f.eventType })}
                expanded={search.delivery}
                onExpand={(delivery) => go({ delivery })}
              />
            )}
          </main>
        </div>
      )}
      <EditorHost projectId={projectId} />
      <SecretDialog />
      <PauseDialog />
    </div>
  );
}
