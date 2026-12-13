// /notifications: the inbox and the notification settings (channels, mutes,
// quiet hours), one segmented switch apart. ?tab=settings opens the second.
import { useNavigate } from "@tanstack/react-router";
import { Inbox as InboxIcon, Settings2 } from "lucide-react";
import { useEffect } from "react";
import { setAppContext } from "@/app/context";
import { notificationsRoute } from "@/app/router";
import { Segmented } from "@/ui/segmented";
import { Inbox } from "./Inbox";
import { unreadLabel } from "./logic";
import { useUnread } from "./queries";
import { NotifySettings } from "./Settings";

type Tab = "inbox" | "settings";

export function NotificationsPage() {
  const { tab } = notificationsRoute.useSearch();
  const navigate = useNavigate({ from: notificationsRoute.fullPath });
  const unread = useUnread().data?.unread;
  useEffect(() => setAppContext({ view: "notifications", selection: [] }), []);
  const value: Tab = tab ?? "inbox";
  return (
    <div className="mx-auto flex h-full max-w-3xl flex-col px-2 pt-6">
      <header className="flex shrink-0 items-end justify-between gap-4 pb-4">
        <div className="min-w-0">
          <h1 className="font-display text-2xl font-semibold">Notifications</h1>
          <div className="h-5 text-[13px] text-fg-muted tabular-nums" aria-live="polite">
            {unread === undefined ? " " : unread ? `${unreadLabel(unread)} unread` : "All caught up"}
          </div>
        </div>
        <Segmented<Tab>
          aria-label="Notifications view"
          value={value}
          onChange={(v) => void navigate({ search: { tab: v === "settings" ? "settings" : undefined }, replace: true })}
          items={[
            { value: "inbox", label: "Inbox", icon: InboxIcon },
            { value: "settings", label: "Settings", icon: Settings2 },
          ]}
        />
      </header>
      {value === "settings" ? <NotifySettings /> : <Inbox />}
    </div>
  );
}
