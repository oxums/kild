import { Outlet } from "@tanstack/react-router";
import { ComponentDialogHost } from "@/screens/component-disable";
import { RecoveryKeyDialogHost } from "@/settings/security";
import { TopBar } from "./TopBar";

/** Signed-in frame: top bar over a full-height work area. Desktop only (D30). */
export function AppShell() {
  return (
    <div className="flex h-full min-w-[960px] flex-col">
      <TopBar />
      <main className="min-h-0 flex-1 px-5 pb-5">
        <Outlet />
      </main>
      <RecoveryKeyDialogHost />
      <ComponentDialogHost />
    </div>
  );
}
