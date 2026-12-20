// The setup wizard's Summary row for GitHub, shaped like the other Summary
// rows: one status line, and "Connect" opening a popover with the one-click
// GitHub App creation (or later in Settings → GitHub).
import { Popover } from "@base-ui/react/popover";
import { Link } from "@tanstack/react-router";
import { cn } from "@/lib/cn";
import { popupClass } from "@/screens/doctor-parts";
import { Button, buttonVariants } from "@/ui/button";
import { reposLabel } from "./logic";
import { CreateAppButton, GitHubMark, WebhookNote } from "./parts";
import { useGitHubSources } from "./queries";

/** `blocked`: why creating it now would be wrong (e.g. the public address isn't applied yet). */
export function GitHubSetupCard({ blocked }: { blocked?: string }) {
  const q = useGitHubSources();
  const s = q.data;
  const app = s?.apps[0];
  return (
    <div className="flex items-center gap-3 rounded-lg px-3 py-2 shadow-[inset_0_0_0_1px_var(--color-line)]">
      <span className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">
        <GitHubMark size={14} />
      </span>
      <div className="min-w-0 flex-1">
        <div className="text-[13px] text-fg">GitHub</div>
        <div className="truncate text-xs text-fg-muted">
          {q.error
            ? "Can't check right now · Settings › GitHub"
            : !s
              ? "Checking…"
              : app
                ? `${app.appName || app.slug} · ${reposLabel([app])}`
                : "Optional · private repos, deploy on push"}
        </div>
      </div>
      {app ? (
        <Link to="/settings" search={{ section: "sources.github" }} className={buttonVariants({ size: "xs", variant: "ghost" })}>
          Manage
        </Link>
      ) : (
        s?.canManage && (
          <Popover.Root>
            <Popover.Trigger render={<Button size="xs" variant="secondary" />}>Connect</Popover.Trigger>
            <Popover.Portal>
              <Popover.Positioner side="top" align="end" sideOffset={6} collisionPadding={12} className="z-50">
                <Popover.Popup className={cn(popupClass, "flex w-80 flex-col gap-2.5")}>
                  <p className="text-xs text-pretty text-fg-muted">One click creates this server's GitHub App: private repositories, and a deploy on every push. GitHub asks you to confirm it, then which account and repositories to install it on.</p>
                  <CreateAppButton size="xs" disabled={blocked} />
                  <WebhookNote reachable={s.webhooksReachable} publicUrl={s.publicUrl} />
                </Popover.Popup>
              </Popover.Positioner>
            </Popover.Portal>
          </Popover.Root>
        )
      )}
    </div>
  );
}
