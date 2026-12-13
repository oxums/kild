// Live events → notification caches, patched in place (setQueryData). Topic
// "user" (the socket maps it to user.<my id>, core/live/session.go); kinds (payload = JSON):
//   notification.created  InboxItem   → on top of every list, one more unread, maybe a toast
//   notification.changed  {unread}    → another tab or device read/deleted something
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useRouter } from "@tanstack/react-router";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { getSetting } from "@/settings/store";
import { toast } from "@/ui/toast";
import { isExternal } from "./logic";
import { markRead, nk, putNew } from "./queries";
import type { InboxItem, UnreadCount } from "./types";

const json = <T>(ev: Event): T | undefined => (ev.payload.case === "json" ? parseJsonBytes<T>(ev.payload.value) : undefined);

/** Applies one event to the caches. Returns the new item for notification.created, else null. */
export function applyNotifyEvent(qc: QueryClient, ev: Event): InboxItem | null {
  switch (ev.kind) {
    case "notification.created": {
      const item = json<InboxItem>(ev);
      if (item) putNew(qc, item);
      return item ?? null;
    }
    case "notification.changed": {
      const c = json<UnreadCount>(ev);
      // Same count as ours: the echo of this tab's own change, already applied. Refetching would
      // pull just-read rows out of the Unread list under the pointer.
      if (c && qc.getQueryData<UnreadCount>(nk.unread)?.unread === c.unread) return null;
      if (c) qc.setQueryData<UnreadCount>(nk.unread, { unread: c.unread });
      void qc.invalidateQueries({ queryKey: nk.inboxes });
      return null;
    }
  }
  return null;
}

/** Should a new notification pop a toast (ui.notify.toast)? */
export function wantsToast(item: InboxItem, mode = getSetting("ui.notify.toast")): boolean {
  return mode === "all" || (mode === "critical" && item.severity === "critical");
}

/** Marks the item read and follows its link: dashboard paths in the app, absolute URLs in a new tab. */
export function openItem(qc: QueryClient, item: InboxItem, push: (path: string) => void) {
  if (!item.read) void markRead(qc, [item.id]);
  if (!item.link) return;
  if (isExternal(item.link)) window.open(item.link, "_blank", "noopener,noreferrer");
  else push(item.link);
}

/** Keeps the inbox and the bell live for the signed-in user. Mount once (the bell does). */
export function useNotifyLive() {
  const qc = useQueryClient();
  const router = useRouter();
  useTopic("user", (ev) => {
    const item = applyNotifyEvent(qc, ev);
    if (!item || !wantsToast(item)) return;
    toast({
      id: `notify-${item.id}`,
      title: item.title,
      description: item.body,
      tone: item.severity === "critical" ? "danger" : item.severity === "warning" ? "neutral" : "info",
      duration: getSetting("ui.notify.toast_duration"),
      action: { label: item.link ? "Open" : "Inbox", onClick: () => (item.link ? openItem(qc, item, (p) => router.history.push(p)) : router.history.push("/notifications")) },
    });
  });
}
