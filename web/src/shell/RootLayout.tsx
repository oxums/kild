import { Outlet } from "@tanstack/react-router";
import { useQuery } from "@tanstack/react-query";
import { useEffect } from "react";
import { sessionQuery } from "@/api/queries";
import { loadSettings } from "@/app/boot";
import { ReconnectPill } from "@/live/ReconnectPill";
import { ConfirmHost } from "@/ui/confirm";
import { ContextMenuHost } from "@/ui/context-menu";
import { Toaster } from "@/ui/toast";
import { TooltipProvider } from "@/ui/tooltip";
import { CommandPalette } from "./CommandPalette";
import { startHotkeys } from "./hotkeys";
import { MockBadge } from "./MockBadge";
import { ShortcutSheet } from "./ShortcutSheet";
import "./actions";

export function RootLayout() {
  useEffect(startHotkeys, []);
  // Per-user settings arrive with the session: reload them after every sign-in.
  const userId = useQuery(sessionQuery).data?.user.id;
  useEffect(() => {
    if (userId) void loadSettings();
  }, [userId]);
  return (
    <TooltipProvider>
      <Outlet />
      <CommandPalette />
      <ShortcutSheet />
      <ReconnectPill />
      <MockBadge />
      <ContextMenuHost />
      <ConfirmHost />
      <Toaster />
    </TooltipProvider>
  );
}
