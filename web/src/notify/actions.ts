// Notification actions for the palette and shortcuts (`g n` like GitHub,
// Shift+N toggles the bell). Registered from shell/actions.ts.
import { Bell, BellRing, CheckCheck, Settings2 } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { setBellOpen, toggleBell } from "./parts";
import { markAllRead, nk } from "./queries";
import type { UnreadCount } from "./types";

const go = (tab?: "settings") => {
  setBellOpen(false);
  void router.navigate({ to: "/notifications", search: { tab } });
};

registerActions([
  { id: "nav.notifications", title: "Notifications", group: "Navigate", icon: Bell, shortcut: ["g", "n"], keywords: ["inbox", "alerts", "bell"], run: () => go() },
  { id: "notify.settings", title: "Notification settings", group: "Notifications", icon: Settings2, keywords: ["channels", "slack", "discord", "email", "webhook", "mute", "quiet hours"], run: () => go("settings") },
  {
    id: "notify.readAll",
    title: "Mark all notifications read",
    group: "Notifications",
    icon: CheckCheck,
    keywords: ["inbox", "clear", "caught up"],
    disabled: () => ((queryClient.getQueryData<UnreadCount>(nk.unread)?.unread ?? 1) > 0 ? false : "Nothing unread"),
    run: () => markAllRead(queryClient),
  },
  // In the shortcut sheet, not the palette (the palette has "Notifications").
  { id: "notify.bell", title: "Show latest notifications", group: "Notifications", icon: BellRing, shortcut: ["shift", "n"], when: () => false, run: () => toggleBell() },
]);
