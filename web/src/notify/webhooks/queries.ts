// Query keys, hooks, cache reducers and the webhook actions. Live events
// (live.ts) and the answers to this tab's own writes go through the same
// reducers, so an answer and the event announcing it land as one change.
import { useInfiniteQuery, useQuery, type InfiniteData, type QueryClient } from "@tanstack/react-query";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { hooks } from "./api";
import { etagOf, summaryOf, upsertDelivery, usesSecret, type DeliveryFilter } from "./logic";
import { useHookSetting } from "./settings";
import { setHookUi, showSecret } from "./store";
import type { DeliveryPage, DeliveryStatus, Webhook, WebhookDelivery, WebhookDeliverySummary, WebhookInput } from "./types";

export const wk = {
  all: ["webhooks"] as const,
  events: ["webhooks", "event-types"] as const,
  list: (projectId: string) => ["webhooks", "list", projectId] as const,
  deliveriesAll: ["webhooks", "deliveries"] as const,
  /** webhookId "" = every webhook of the project. */
  deliveries: (projectId: string, webhookId: string, f: DeliveryFilter) => ["webhooks", "deliveries", projectId, webhookId, f.status ?? "", f.eventType ?? ""] as const,
  delivery: (id: string) => ["webhooks", "delivery", id] as const,
};

export type DeliveryPages = InfiniteData<DeliveryPage, string | undefined>;

export const errText = (e: unknown) => {
  const x = e as { message?: string; detail?: string };
  return [x?.message, x?.detail].filter(Boolean).join(". ") || String(e);
};

// ---------------------------------------------------------------- hooks

export const useEventTypes = () => useQuery({ queryKey: wk.events, queryFn: () => hooks.eventTypes(), staleTime: 10 * 60_000 });

/** A project's webhooks. Live events keep them current, so they never go stale by time. */
export const useWebhooks = (projectId: string) => useQuery({ queryKey: wk.list(projectId), queryFn: () => hooks.list(projectId), staleTime: Infinity });

export function useDeliveries(projectId: string, webhookId: string, f: DeliveryFilter) {
  const limit = useHookSetting("ui.webhooks.page_size");
  return useInfiniteQuery({
    queryKey: wk.deliveries(projectId, webhookId, f),
    queryFn: ({ pageParam }) => hooks.deliveries(webhookId ? { webhookId } : { projectId }, { status: f.status, eventType: f.eventType, after: pageParam, limit }),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next || undefined,
    staleTime: Infinity,
  });
}

export const useDelivery = (id: string | null) =>
  useQuery({ queryKey: wk.delivery(id ?? ""), queryFn: () => hooks.delivery(id!), enabled: !!id, staleTime: 5_000 });

// ---------------------------------------------------------------- reducers

export function putWebhook(qc: QueryClient, w: Webhook) {
  qc.setQueryData<Webhook[]>(wk.list(w.projectId), (l) => {
    if (!l) return l;
    const i = l.findIndex((x) => x.id === w.id);
    if (i < 0) return [...l, w];
    // Never step back to an older version (a slow answer after a newer live event).
    if (Date.parse(l[i]!.updatedAt) > Date.parse(w.updatedAt)) return l;
    return l.map((x) => (x.id === w.id ? w : x));
  });
}

export function dropWebhook(qc: QueryClient, projectId: string, id: string) {
  qc.setQueryData<Webhook[]>(wk.list(projectId), (l) => l?.filter((x) => x.id !== id));
  // Its deliveries stay readable by id, but leave the per-webhook logs.
  qc.removeQueries({ queryKey: ["webhooks", "deliveries", projectId, id] });
}

/** A delivery summary into every loaded log whose filter it matches. */
export function putSummary(qc: QueryClient, s: WebhookDeliverySummary) {
  for (const [key] of qc.getQueriesData<DeliveryPages>({ queryKey: wk.deliveriesAll })) {
    const [, , projectId, webhookId, status, eventType] = key as unknown as [string, string, string, string, string, string];
    if (projectId !== s.projectId) continue;
    const f: DeliveryFilter = { status: (status || undefined) as DeliveryStatus | undefined, eventType: eventType || undefined };
    qc.setQueryData<DeliveryPages>(key, (d) => upsertDelivery(d, s, f, webhookId || undefined));
  }
  // A full delivery that is open: refetch it once the summary is newer.
  const full = qc.getQueryData<WebhookDelivery>(wk.delivery(s.id));
  if (full && Date.parse(full.updatedAt) < Date.parse(s.updatedAt)) void qc.invalidateQueries({ queryKey: wk.delivery(s.id), exact: true });
}

export function putDelivery(qc: QueryClient, d: WebhookDelivery) {
  qc.setQueryData(wk.delivery(d.id), d);
  putSummary(qc, summaryOf(d));
}

// ---------------------------------------------------------------- actions

export async function createWebhook(qc: QueryClient, projectId: string, input: WebhookInput): Promise<Webhook> {
  const { webhook, secret } = await hooks.create(projectId, input);
  putWebhook(qc, webhook);
  const title = `“${webhook.name}” is ready`;
  if (usesSecret(webhook)) showSecret({ webhookId: webhook.id, title, secret, why: "created" });
  else toast({ tone: "success", title, action: { label: "Send test", onClick: () => void sendTest(qc, webhook) } });
  return webhook;
}

export async function updateWebhook(qc: QueryClient, w: Webhook, patch: WebhookInput): Promise<Webhook> {
  const next = await hooks.update(w.id, patch, etagOf(w));
  putWebhook(qc, next);
  return next;
}

export async function deleteWebhook(qc: QueryClient, w: Webhook): Promise<boolean> {
  const ok = await confirm({
    title: `Delete “${w.name}”?`,
    body: `Kild stops sending events to ${host(w.url)} at once, and queued retries do nothing. Its delivery log stays readable by delivery id until webhooks.log.retention prunes it. This can't be undone; to stop deliveries for a while, pause it instead.`,
    confirmLabel: "Delete webhook",
    danger: true,
    typeToConfirm: w.name,
  });
  if (!ok) return false;
  try {
    await hooks.remove(w.id, w.name);
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't delete “${w.name}”`, description: errText(err) });
    return false;
  }
  dropWebhook(qc, w.projectId, w.id);
  toast({ tone: "success", title: `Deleted “${w.name}”` });
  return true;
}

export async function rotateSecret(qc: QueryClient, w: Webhook): Promise<void> {
  const ok = await confirm({
    title: `Rotate the signing secret of “${w.name}”?`,
    body: "Kild makes a new secret and signs every delivery with both secrets for a while (webhooks.secret.rotation_overlap, 24 hours by default): put the new one in your receiver during that window and no event fails verification. After it, only the new secret signs.",
    confirmLabel: "Rotate secret",
  });
  if (!ok) return;
  try {
    const { webhook, secret } = await hooks.rotateSecret(w.id);
    putWebhook(qc, webhook);
    showSecret({ webhookId: w.id, title: `New secret for “${w.name}”`, secret, previousExpires: webhook.prevSecretUntil, why: "rotated" });
  } catch (err) {
    toast({ tone: "danger", title: "Couldn't rotate the secret", description: errText(err) });
  }
}

export async function revealSecret(w: Webhook): Promise<void> {
  const ok = await confirm({
    title: `Show the signing secret of “${w.name}”?`,
    body: "Anyone who sees it can forge deliveries that your receiver will trust. Make sure nobody is looking at your screen and you aren't sharing it.",
    confirmLabel: "Show secret",
  });
  if (!ok) return;
  try {
    const s = await hooks.revealSecret(w.id);
    showSecret({ webhookId: w.id, title: `Signing secret of “${w.name}”`, secret: s.secret, previous: s.previous, previousExpires: s.previousExpires, why: "revealed" });
  } catch (err) {
    toast({ tone: "danger", title: "Couldn't show the secret", description: errText(err) });
  }
}

export async function pauseWebhook(qc: QueryClient, w: Webhook, reason: string): Promise<boolean> {
  try {
    putWebhook(qc, await hooks.pause(w.id, reason.trim() || undefined));
    toast({ title: `Paused “${w.name}”`, description: "No new deliveries go out and scheduled retries fail as paused. Resume, then Resend failed, to catch up.", undo: () => void resumeWebhook(qc, w) });
    return true;
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't pause “${w.name}”`, description: errText(err) });
    return false;
  }
}

export async function resumeWebhook(qc: QueryClient, w: Webhook): Promise<void> {
  try {
    putWebhook(qc, await hooks.resume(w.id));
    toast({ tone: "success", title: `Resumed “${w.name}”`, description: w.paused ? "Missed events? Use Resend failed since… to send them again." : undefined });
  } catch (err) {
    toast({ tone: "danger", title: `Couldn't resume “${w.name}”`, description: errText(err) });
  }
}

/** Sends a test now; the result shows inline on the row (and in the log). */
export async function sendTest(qc: QueryClient, w: Webhook): Promise<void> {
  try {
    const d = await hooks.test(w.id);
    putDelivery(qc, d);
    setHookUi((s) => ({ tests: { ...s.tests, [w.id]: { delivery: d, at: Date.now() } } }));
  } catch (err) {
    setHookUi((s) => ({ tests: { ...s.tests, [w.id]: { error: errText(err), at: Date.now() } } }));
  }
}

export async function redeliver(qc: QueryClient, id: string): Promise<void> {
  try {
    const d = await hooks.redeliver(id);
    putDelivery(qc, d);
    setHookUi((s) => ({ redeliveries: { ...s.redeliveries, [id]: { delivery: d, at: Date.now() } } }));
  } catch (err) {
    setHookUi((s) => ({ redeliveries: { ...s.redeliveries, [id]: { error: errText(err), at: Date.now() } } }));
  }
}

export async function resendFailed(w: Webhook, sinceMs: number, label: string): Promise<void> {
  const since = new Date(Date.now() - sinceMs).toISOString();
  try {
    const { queued } = await hooks.resendFailed(w.id, since);
    toast(
      queued
        ? { tone: "success", title: `Resending ${queued} failed deliver${queued === 1 ? "y" : "ies"}`, description: `Each one starts a fresh retry schedule with its original webhook-id${w.paused ? ". The webhook is paused: resume it or they fail again as paused" : ""}.` }
        : { title: "Nothing to resend", description: `“${w.name}” has no failed deliveries from the last ${label}.` },
    );
  } catch (err) {
    toast({ tone: "danger", title: "Couldn't resend failed deliveries", description: errText(err) });
  }
}

export const host = (url: string) => {
  try {
    return new URL(url).host;
  } catch {
    return url;
  }
};

/** The cached webhook (menus and the palette run outside React). */
export const cachedWebhook = (qc: QueryClient, projectId: string, id: string) => qc.getQueryData<Webhook[]>(wk.list(projectId))?.find((w) => w.id === id);
