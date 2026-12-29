import { Outlet } from "@tanstack/react-router";
import { AssistantHost } from "@/assistant/AssistantHost";
import { BackupsHost } from "@/backups/BackupsHost";
import { PlacementHost } from "@/nodes/PlacementHost";
import { HaHost } from "@/data/ha/HaHost";
import { UpgradeHost } from "@/data/UpgradeHost";
import { EnvsHost } from "@/envs/EnvsHost";
import { FilesHost } from "@/files/FilesHost";
import { GatesHost } from "@/gates/GatesHost";
import { ChangePasswordHost } from "@/password/ChangeDialog";
import { RegistriesHost } from "@/registries/RegistriesHost";
import { ReleaseHost } from "@/release/ReleaseHost";
import { RotationHost } from "@/rotation/RotationHost";
import { ComponentDialogHost } from "@/screens/component-disable";
import { RecoveryKeyDialogHost } from "@/settings/security";
import { GitHubUrlsHost } from "@/sources/AppUrls";
import { SaveTemplateHost } from "@/templates/export/SaveTemplateHost";
import { TopBar } from "./TopBar";

/** Signed-in frame: top bar over a full-height work area. Desktop only (D30): 800px is where the top bar still fits (790 on Sandboxes). */
export function AppShell() {
  return (
    <div className="flex h-full min-w-[800px] flex-col">
      <TopBar />
      <main className="min-h-0 flex-1 px-5 pb-5">
        <Outlet />
      </main>
      <RecoveryKeyDialogHost />
      <ChangePasswordHost />
      <ComponentDialogHost />
      {/* Create GitHub App and Update URLs: the addresses GitHub is given (src/sources/AppUrls.tsx, D141). */}
      <GitHubUrlsHost />
      <BackupsHost />
      <PlacementHost />
      {/* The guided Postgres upgrade of a database (src/data/Upgrade*.tsx, D364). */}
      <UpgradeHost />
      <HaHost />
      {/* Add or change a registry login, from settings, a failed deployment or an image field (src/registries, D372). */}
      <RegistriesHost />
      {/* Duplicate, sync, protection, change requests and PR environments (src/envs, src/previews). */}
      <EnvsHost />
      {/* Deploy gates: approvals, windows, break glass, scheduled changes (src/gates). */}
      <GatesHost />
      {/* Blue-green and canary releases of the open environment, live (src/release, D196). */}
      <ReleaseHost />
      {/* Secret rotation: live runs of the open environment and the Rotate, Schedule and History views (src/rotation, D205). */}
      <RotationHost />
      {/* The file browser sheet (src/files, D26). */}
      <FilesHost />
      {/* Save as template: the environment export wizard (src/templates/export). */}
      <SaveTemplateHost />
      {/* The assistant chat panel (src/assistant, D106), loaded on first open (mod+J). */}
      <AssistantHost />
    </div>
  );
}
