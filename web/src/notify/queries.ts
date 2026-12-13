// Query keys, hooks, cache reducers and the inbox actions. Live events (live.ts)
// and optimistic writes go through the same reducers, so a notification read
// here and the event announcing it land as one change.
import { useInfiniteQuery, useQuery, useQueryClient, type InfiniteData, type QueryClient } from "@tanstack/react-query";
import { useLiveStatus } from "@/live/LiveProvider";
import { useSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { notify } from "./api";
import { newestFirst } from "./logic";
import type { Channel, InboxItem, InboxPage, Prefs, UnreadCount } from "./types";

export const nk = {
  all: ["notify"] as const,
  inboxes: ["notify", "inbox"] as const,
  inbox: (unreadOnly: boolean) => ["notify", "inbox", unreadOnly] as const,
  unread: ["notify", "unread"] as const,
  events: ["notify", "events"] as const,
  prefs: ["notify", "prefs"] as const,
  /** Personal channels ("") or a project's. */
  channels: (projectId = "") => ["notify", "channels", projectId] as const,
};

export type Pages = InfiniteData<InboxPage, string | undefined>;

// ---------------------------------------------------------------- hooks

/** The bell's count. Live events keep it current; while the socket is down it polls every ui.notify.poll_interval. */
export function useUnread() {
  const offline = useLiveStatus() !== "open";
  const every = useSetting("ui.notify.poll_interval");
  return useQuery({ queryKey: nk.unread, queryFn: () => notify.unreadCount(), refetchInterval: offline ? every : false, staleTime: 30_000 });
}

export function useInbox(unreadOnly: boolean, enabled = true) {
  const qc = useQueryClient();
  const limit = useSetting("ui.notify.page_size");
  return useInfiniteQuery({
    queryKey: nk.inbox(unreadOnly),
    queryFn: async ({ pageParam }) => {
      const page = await notify.inbox({ unread: unreadOnly || undefined, after: pageParam, limit });
      if (!pageParam) qc.setQueryData<UnreadCount>(nk.unread, { unread: page.unread });
      return page;
    },
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next || undefined,
    enabled,
    staleTime: 15_000,
  });
}

export const useEvents = () => useQuery({ queryKey: nk.events, queryFn: () => notify.events(), staleTime: 10 * 60_000 });
export const usePrefs = () => useQuery({ queryKey: nk.prefs, queryFn: () => notify.prefs(), staleTime: 60_000 });
export const useChannels = (projectId?: string) =>
  useQuery({ queryKey: nk.channels(projectId), queryFn: () => notify.channels(projectId), staleTime: 30_000 });

// ---------------------------------------------------------------- reducers

export function prependItem(data: Pages | undefined, item: InboxItem): Pages | undefined {
  if (!data?.pages[0] || data.pages.some((p) => p.items.some((x) => x.id === item.id))) return data;
  const [first, ...rest] = data.pages;
  return { ...data, pages: [{ ...first, items: [item, ...first.items].sort(newestFirst) }, ...rest] };
}

export function patchItems(data: Pages | undefined, ids: Set<string> | "all", patch: (x: InboxItem) => InboxItem): Pages | undefined {
  if (!data) return data;
  return { ...data, pages: data.pages.map((p) => ({ ...p, items: p.items.map((x) => (ids === "all" || ids.has(x.id) ? patch(x) : x)) })) };
}

export function removeItems(data: Pages | undefined, keep: (x: InboxItem) => boolean): Pages | undefined {
  if (!data) return data;
  return { ...data, pages: data.pages.map((p) => ({ ...p, items: p.items.filter(keep) })) };
}

/** Every item loaded in any inbox list, once each. */
export function loadedItems(qc: QueryClient): InboxItem[] {
  const seen = new Map<string, InboxItem>();
  for (const [, d] of qc.getQueriesData<Pages>({ queryKey: nk.inboxes })) for (const p of d?.pages ?? []) for (const x of p.items) seen.set(x.id, x);
  return [...seen.values()];
}

const setUnread = (qc: QueryClient, n: number | ((n: number) => number)) =>
  qc.setQueryData<UnreadCount>(nk.unread, (u) => ({ unread: Math.max(0, typeof n === "number" ? n : n(u?.unread ?? 0)) }));

/** A new notification: on top of every list, one more unread. */
export function putNew(qc: QueryClient, item: InboxItem) {
  const already = loadedItems(qc).some((x) => x.id === item.id);
  qc.setQueriesData<Pages>({ queryKey: nk.inboxes }, (d) => prependItem(d, item));
  if (!already && !item.read) setUnread(qc, (n) => n + 1);
}

const errText = (e: unknown) => {
  const x = e as { message?: string; detail?: string };
  return [x?.message, x?.detail].filter(Boolean).join(". ") || String(e);
};

// ---------------------------------------------------------------- actions

/** Marks items read (or unread) at once; the server's count replaces the guess when it answers. */
export async function markRead(qc: QueryClient, ids: string[], read = true): Promise<void> {
  if (!ids.length) return;
  const set = new Set(ids);
  const flips = loadedItems(qc).filter((x) => set.has(x.id) && x.read !== read).length;
  const at = new Date().toISOString();
  qc.setQueriesData<Pages>({ queryKey: nk.inboxes }, (d) => patchItems(d, set, (x) => ({ ...x, read, readAt: read ? (x.readAt ?? at) : undefined })));
  setUnread(qc, (n) => n + (read ? -flips : flips));
  try {
    setUnread(qc, (await notify.markRead(ids, read)).unread);
  } catch (err) {
    void qc.invalidateQueries({ queryKey: nk.all });
    toast({ tone: "danger", title: `Couldn't mark ${ids.length === 1 ? "it" : `${ids.length} notifications`} ${read ? "read" : "unread"}`, description: errText(err) });
  }
}

/** Everything read. The toast's Undo marks the ones that were unread (and loaded) unread again. */
export async function markAllRead(qc: QueryClient): Promise<void> {
  const before = loadedItems(qc).filter((x) => !x.read).map((x) => x.id);
  const at = new Date().toISOString();
  qc.setQueriesData<Pages>({ queryKey: nk.inboxes }, (d) => patchItems(d, "all", (x) => (x.read ? x : { ...x, read: true, readAt: at })));
  setUnread(qc, 0);
  try {
    setUnread(qc, (await notify.markAllRead()).unread);
    toast({ id: "notify-all-read", title: "All caught up", description: "Every notification is marked read.", tone: "success", undo: before.length ? () => markRead(qc, before, false) : undefined });
  } catch (err) {
    void qc.invalidateQueries({ queryKey: nk.all });
    toast({ tone: "danger", title: "Couldn't mark everything read", description: errText(err) });
  }
}

/** Deletes notifications; more than one asks first. */
export async function removeNotifications(qc: QueryClient, ids: string[]): Promise<void> {
  if (!ids.length) return;
  if (ids.length > 1 && !(await confirm({ title: `Delete ${ids.length} notifications?`, body: "They leave your inbox on every device. This can't be undone.", confirmLabel: "Delete", danger: true }))) return;
  const set = new Set(ids);
  const unreadGone = loadedItems(qc).filter((x) => set.has(x.id) && !x.read).length;
  qc.setQueriesData<Pages>({ queryKey: nk.inboxes }, (d) => removeItems(d, (x) => !set.has(x.id)));
  setUnread(qc, (n) => n - unreadGone);
  try {
    // The server takes up to 500 ids per call.
    for (let i = 0; i < ids.length; i += 500) setUnread(qc, (await notify.removeMany(ids.slice(i, i + 500))).unread);
  } catch (err) {
    void qc.invalidateQueries({ queryKey: nk.all });
    toast({ tone: "danger", title: `Couldn't delete ${ids.length === 1 ? "the notification" : `${ids.length} notifications`}`, description: errText(err) });
  }
}

/** Deletes every read notification after a confirmation. */
export async function clearRead(qc: QueryClient): Promise<void> {
  if (!(await confirm({ title: "Clear read notifications?", body: "Every notification you've read leaves your inbox, on every device. Unread ones stay. This can't be undone.", confirmLabel: "Clear read", danger: true }))) return;
  try {
    const { deleted } = await notify.clearRead();
    qc.setQueriesData<Pages>({ queryKey: nk.inboxes }, (d) => removeItems(d, (x) => !x.read));
    toast({ tone: "success", title: deleted ? `Cleared ${deleted} read notification${deleted === 1 ? "" : "s"}` : "Nothing to clear", description: deleted ? undefined : "You have no read notifications." });
  } catch (err) {
    toast({ tone: "danger", title: "Couldn't clear read notifications", description: errText(err) });
  }
}

/** Saves preferences optimistically; rolls back if the server refuses. */
export async function savePrefs(qc: QueryClient, next: Prefs): Promise<boolean> {
  const before = qc.getQueryData<Prefs>(nk.prefs);
  qc.setQueryData(nk.prefs, next);
  try {
    qc.setQueryData(nk.prefs, await notify.setPrefs(next));
    return true;
  } catch (err) {
    if (before) qc.setQueryData(nk.prefs, before);
    toast({ tone: "danger", title: "Couldn't save notification preferences", description: errText(err) });
    return false;
  }
}

/** Adds an event to the muted list after a small confirmation. */
export async function muteEvent(qc: QueryClient, event: string, title?: string): Promise<void> {
  const prefs = qc.getQueryData<Prefs>(nk.prefs) ?? (await qc.fetchQuery({ queryKey: nk.prefs, queryFn: () => notify.prefs() }).catch(() => undefined));
  if (!prefs) return void toast({ tone: "danger", title: "Couldn't load your preferences", description: "Try again in a moment, or mute it from Notifications › Settings." });
  if (prefs.muted.includes(event)) return void toast({ title: `“${title ?? event}” is already muted` });
  const ok = await confirm({
    title: `Mute “${title ?? event}”?`,
    body: `You won't get ${event} notifications anywhere: not in the inbox, not by email, Slack or any other channel of yours. Project channels still get them. Unmute in Notifications › Settings.`,
    confirmLabel: "Mute",
  });
  if (!ok) return;
  if (await savePrefs(qc, { ...prefs, muted: [...prefs.muted, event] }))
    toast({ tone: "success", title: `Muted “${title ?? event}”`, undo: () => savePrefs(qc, { ...(qc.getQueryData<Prefs>(nk.prefs) ?? prefs), muted: (qc.getQueryData<Prefs>(nk.prefs) ?? prefs).muted.filter((m) => m !== event) }) });
}

// ---------------------------------------------------------------- channels

export function putChannel(qc: QueryClient, c: Channel, projectId?: string) {
  qc.setQueryData<Channel[]>(nk.channels(projectId), (l) => {
    if (!l) return l;
    const i = l.findIndex((x) => x.id === c.id);
    return i < 0 ? [...l, c] : l.map((x) => (x.id === c.id ? c : x));
  });
}

export const dropChannel = (qc: QueryClient, id: string, projectId?: string) =>
  qc.setQueryData<Channel[]>(nk.channels(projectId), (l) => l?.filter((x) => x.id !== id));
