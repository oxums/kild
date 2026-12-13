// The setup wizard's Summary card for GitHub: create the instance's GitHub App
// now (one click), or later in Settings → Sources.
import { Link } from "@tanstack/react-router";
import { reposLabel } from "./logic";
import { CreateAppButton, GitHubMark, WebhookNote } from "./parts";
import { useGitHubSources } from "./queries";

/** `blocked`: why creating it now would be wrong (e.g. the public address isn't applied yet). */
export function GitHubSetupCard({ blocked }: { blocked?: string }) {
  const q = useGitHubSources();
  const s = q.data;
  const app = s?.apps[0];
  return (
    <div className="flex items-start gap-3 rounded-lg px-3 py-2 shadow-[inset_0_0_0_1px_var(--color-line)]">
      <span className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">
        <GitHubMark size={14} />
      </span>
      <div className="flex min-w-0 flex-1 flex-col gap-1.5">
        <div>
          <div className="text-[13px] text-fg">GitHub</div>
          <div className="truncate text-xs text-fg-muted">
            {q.error
              ? "Can't check right now. Connect it later in Settings → Sources."
              : !s
                ? "Checking…"
                : app
                  ? `${app.appName || app.slug} · ${reposLabel([app])}`
                  : "Optional: deploy private repositories and redeploy on every push."}
          </div>
        </div>
        {s && !app && s.canManage && (
          <>
            <CreateAppButton size="xs" disabled={blocked} />
            <WebhookNote reachable={s.webhooksReachable} publicUrl={s.publicUrl} />
          </>
        )}
      </div>
      {app && (
        <Link to="/settings" search={{ section: "sources.github" }} className="mt-1 text-xs text-accent hover:underline">
          Manage
        </Link>
      )}
    </div>
  );
}
