// Settings → GitHub: the instance's GitHub App (create, install elsewhere,
// manage, refresh, remove) and your own GitHub account. Admins manage the app;
// everyone sees what it can reach and can grant it more on GitHub.
import { Link } from "@tanstack/react-router";
import { useQuery } from "@tanstack/react-query";
import { AlertCircle, Copy, ExternalLink, Link2, MoreHorizontal, Plus, RefreshCw, Settings2, ShieldAlert, ShieldCheck, Trash2, Webhook } from "lucide-react";
import { useEffect } from "react";
import { AnimatePresence, motion } from "motion/react";
import { copy, errorText } from "@/panel/ops";
import { useSpring } from "@/lib/motion";
import { cn } from "@/lib/cn";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { Button, IconButton } from "@/ui/button";
import { AccessPrompt, accessEntries } from "./AccessPrompt";
import { addRepositories, deleteGitHubApp, openOnGitHub, refreshApps } from "./actions";
import { sources } from "./api";
import { appUrlsKey, openUpdateUrls } from "./AppUrls";
import { reposLabel } from "./logic";
import { AccountChip, Avatar, CreateAppButton, GitHubMark, WebhookNote } from "./parts";
import { checkAccessAgain, seenAccess, useAccessLive, useGitHubSources } from "./queries";
import type { GitHubApp, GitHubInstallation, GitHubSources, SourceAccess } from "./types";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";

// sources.github.share as set for the instance; a workspace can override it.
const SHARE: Record<GitHubSources["share"], string> = {
  members: "Everyone on this instance can deploy its repositories (workspaces can override this).",
  admins: "Only admins can deploy its repositories (workspaces can override this).",
  grants: "Whoever the g/github component's grants allow can deploy its repositories.",
};

export function GitHubSourcesSection() {
  const q = useGitHubSources();
  const spring = useSpring("snappy");
  const s = q.data;
  useAccessLive();
  useEffect(() => seenAccess(s?.apps.map((a) => a.access) ?? []), [s]);
  return (
    <div className="flex flex-col gap-3 px-4 py-3.5">
      <AnimatePresence initial={false} mode="popLayout">
        {q.error ? (
          <motion.p key="err" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} className="flex gap-1.5 text-xs text-danger">
            <AlertCircle size={13} className="mt-0.5 shrink-0" aria-hidden />
            <span>
              Couldn't read the GitHub source. <SettingText text={errorText(q.error)} />{" "}
              <button type="button" className="text-accent hover:underline" onClick={() => void q.refetch()}>
                Try again
              </button>
            </span>
          </motion.p>
        ) : !s ? (
          <motion.div key="load" exit={{ opacity: 0 }} className="flex h-[76px] flex-col gap-2 py-1">
            <Skeleton className="h-4 w-48" />
            <Skeleton className="h-3 w-80" />
            <Skeleton className="h-7 w-36" />
          </motion.div>
        ) : (
          <motion.div key="ok" initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} transition={spring} className="flex flex-col gap-3">
            {s.apps.length === 0 ? (
              <NoApp s={s} />
            ) : (
              s.apps.map((a) => <AppCard key={a.instanceId} app={a} s={s} />)
            )}
            {s.apps.length > 0 && <WebhookNote reachable={s.webhooksReachable} publicUrl={s.publicUrl} />}
            <div className="flex min-h-7 items-center gap-3 border-t border-line pt-3">
              <span className="flex-1 text-xs text-fg-subtle">
                {s.account ? "Your repositories are listed first when you add one." : "Optional: connect your GitHub account so your repositories are listed first. Deploys never need it."}
              </span>
              <AccountChip account={s.account} connectUrl={s.connectUrl} />
              {!s.account && !s.connectUrl && s.apps.length > 0 && <span className="text-2xs text-fg-subtle">Needs GitHub sign-in (Team → Single sign-on)</span>}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function NoApp({ s }: { s: GitHubSources }) {
  return (
    <div className="flex items-start gap-3">
      <span className="grid size-9 shrink-0 place-items-center rounded-lg bg-surface-3 text-fg">
        <GitHubMark size={18} />
      </span>
      <div className="flex min-w-0 flex-1 flex-col gap-2">
        <div>
          <div className="text-[13px] text-fg">Connect GitHub</div>
          <p className="text-xs text-pretty text-fg-subtle">
            {s.canManage
              ? "Kild deploys private repositories, and redeploys on every push, through a GitHub App of its own. You don't register anything by hand:"
              : "No GitHub App yet. Ask an admin to connect GitHub here; until then, public repositories still work by pasting their URL."}
          </p>
        </div>
        {s.canManage && (
          <ol className="flex flex-col gap-1 text-xs text-fg-muted">
            {[
              "Create GitHub App: Kild fills in its name, permissions and addresses, and GitHub asks you to confirm.",
              "GitHub then asks where to install it: pick your account or an organization, and which repositories.",
              "Add a service › GitHub repository: those repositories are listed there to pick from.",
            ].map((t, i) => (
              <li key={i} className="flex gap-2">
                <span className="grid size-4 shrink-0 place-items-center rounded-full bg-surface-3 text-[10px] leading-none text-fg tabular">{i + 1}</span>
                <span className="text-pretty">{t}</span>
              </li>
            ))}
          </ol>
        )}
        {s.canManage && <CreateAppButton />}
        {s.canManage && <WebhookNote reachable={s.webhooksReachable} publicUrl={s.publicUrl} />}
      </div>
    </div>
  );
}

function appEntries(app: GitHubApp, canManage: boolean): MenuEntry[] {
  return [
    { kind: "item", label: "Install on another account…", icon: Plus, onSelect: () => addRepositories(app) },
    { kind: "item", label: "Manage on GitHub", icon: ExternalLink, onSelect: () => openOnGitHub(app.settingsUrl) },
    { kind: "item", label: "Update URLs…", icon: Link2, disabled: canManage ? false : "Only admins can change the GitHub App's URLs", onSelect: () => openUpdateUrls(app) },
    { kind: "item", label: "Refresh", icon: RefreshCw, onSelect: () => void refreshApps() },
    app.access && !app.access.ready
      ? { kind: "submenu", label: "Fix approve from GitHub", icon: ShieldAlert, items: accessEntries(app.access) }
      : { kind: "item", label: "Check approve-from-GitHub permission", icon: ShieldCheck, onSelect: () => void checkAccessAgain() },
    { kind: "item", label: "Copy app link", icon: Copy, onSelect: () => void copy(app.htmlUrl, "link") },
    { kind: "separator" },
    { kind: "item", label: "Remove from Kild…", icon: Trash2, danger: true, disabled: canManage ? false : "Only admins can remove the GitHub App", onSelect: () => void deleteGitHubApp(app) },
  ];
}

/** Admins: whether the App's webhook or homepage on GitHub differ from the configured addresses (read every ui.sources.urls_recheck). */
function useUrlsOff(app: GitHubApp, canManage: boolean): string | null {
  const recheck = useSetting("ui.sources.urls_recheck");
  const { data: v } = useQuery({
    queryKey: appUrlsKey(app.instanceId),
    queryFn: () => sources.appUrls(app.instanceId),
    enabled: canManage && app.running && !app.problem,
    staleTime: recheck,
    retry: false,
  });
  if (!v) return null;
  if (v.webhookDiffers) return `GitHub delivers webhooks to ${v.current.url || "nowhere"}, not ${v.want.webhookUrl}.`;
  if (v.noEvents && v.want.webhookUrl) return "The App's webhook is off on GitHub, so pushes are polled.";
  if (v.homepageDiffers) return `The App's homepage on GitHub is ${v.current.homepageUrl || "empty"}, not ${v.want.homepageUrl}.`;
  return null;
}

function AppCard({ app, s }: { app: GitHubApp; s: GitHubSources }) {
  const menu = useContextMenu(() => appEntries(app, s.canManage));
  const off = useUrlsOff(app, s.canManage);
  const spring = useSpring("bouncy");
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every action is also a button
    <div onContextMenu={menu} className="flex flex-col gap-2.5">
      <div className="flex items-center gap-3">
        <span className="grid size-9 shrink-0 place-items-center rounded-lg bg-surface-3 text-fg">
          <GitHubMark size={18} />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2 text-[13px] text-fg">
            <span className="truncate">{app.appName || app.name}</span>
            {app.slug && <span className="truncate font-mono text-2xs text-fg-subtle">{app.slug}</span>}
            <Tip content={s.webhooksReachable ? "Pushes arrive instantly by webhook" : "GitHub can't reach this server: pushes are checked every minute"}>
              <span className={cn("inline-flex items-center gap-1 rounded-full px-1.5 text-[10px] leading-4", s.webhooksReachable ? "bg-live/12 text-live" : "bg-tint/[0.06] text-fg-subtle")}>
                <Webhook size={10} aria-hidden />
                {s.webhooksReachable ? "webhooks" : "polling"}
              </span>
            </Tip>
            {app.access?.ready && (
              <Tip content={`Approve from GitHub works: the App has ${app.access.permission} everywhere it is installed`}>
                <span className="inline-flex items-center gap-1 rounded-full bg-live/12 px-1.5 text-[10px] leading-4 text-live">
                  <ShieldCheck size={10} aria-hidden />
                  approvals
                </span>
              </Tip>
            )}
            <AnimatePresence initial={false}>
              {off && (
                <Tip content={`${off} Update URLs to fix it.`}>
                  <motion.button
                    type="button"
                    initial={{ opacity: 0, scale: 0.8 }}
                    animate={{ opacity: 1, scale: 1 }}
                    exit={{ opacity: 0, scale: 0.8 }}
                    transition={spring}
                    onClick={() => openUpdateUrls(app)}
                    className="inline-flex items-center gap-1 rounded-full bg-warning/15 px-1.5 text-[10px] leading-4 text-warning transition-[filter] duration-150 hover:brightness-110"
                  >
                    <Link2 size={10} aria-hidden />
                    URLs differ
                  </motion.button>
                </Tip>
              )}
            </AnimatePresence>
          </div>
          <div className="truncate text-xs text-fg-subtle">
            {app.problem ? <span className="text-danger">{app.problem}</span> : `${reposLabel([app])} · ${SHARE[s.share]}`}
          </div>
        </div>
        <Button size="xs" variant="secondary" icon={Plus} onClick={() => addRepositories(app)}>
          Install on another account
        </Button>
        <IconButton label="Manage on GitHub" icon={Settings2} size="icon-sm" onClick={() => openOnGitHub(app.settingsUrl)} />
        <DropdownMenu align="end" entries={appEntries(app, s.canManage)} trigger={<IconButton label="More actions" icon={MoreHorizontal} size="icon-sm" />} />
      </div>
      <AccessPrompt access={app.access} />
      {app.installations.length > 0 ? (
        <ul className="flex flex-col overflow-hidden rounded-md shadow-[0_0_0_1px_var(--color-line)]" aria-label="Installations">
          {app.installations.map((i, n) => (
            <InstallationRow key={i.id} i={i} first={n === 0} access={app.access} />
          ))}
        </ul>
      ) : app.problem ? null : (
        <div className="flex items-center gap-3 rounded-md px-3 py-2.5 text-xs text-fg-subtle shadow-[0_0_0_1px_var(--color-line)]">
          <span className="flex-1">Not installed anywhere yet: install it on an account or organization to pick its repositories.</span>
          <Button size="xs" variant="primary" onClick={() => addRepositories(app)}>
            Install it on an account
          </Button>
        </div>
      )}
    </div>
  );
}

function InstallationRow({ i, first, access }: { i: GitHubInstallation; first: boolean; access?: SourceAccess | null }) {
  // Step 2 of the permission fix, for this installation: the App has checks: write, it hasn't accepted.
  const toAccept = access?.appGranted ? access.installations.find((x) => x.id === String(i.id) && !x.granted && !x.suspended) : undefined;
  const menu = useContextMenu((): MenuEntry[] => [
    ...(toAccept ? [{ kind: "item", label: "Accept the new permission on GitHub", icon: ShieldAlert, onSelect: () => openOnGitHub(toAccept.settingsUrl) } as const] : []),
    { kind: "item", label: "Configure on GitHub", icon: ExternalLink, onSelect: () => openOnGitHub(i.htmlUrl) },
    { kind: "item", label: "Copy account name", icon: Copy, onSelect: () => void copy(i.account, "account name") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; Configure is also a button
    <li onContextMenu={menu} className={cn("group/inst flex h-10 items-center gap-2.5 px-3 text-xs", !first && "border-t border-line")}>
      <Avatar src={i.avatarUrl} login={i.account} org={i.accountType === "Organization"} />
      <span className="truncate text-[13px] text-fg">{i.account}</span>
      <span className="text-2xs text-fg-subtle">{i.accountType === "Organization" ? "Organization" : "User"}</span>
      {toAccept && (
        <Tip content="It hasn't accepted the App's new checks: write permission, so approve-from-GitHub skips its repositories. Open it on GitHub to accept.">
          <button type="button" onClick={() => openOnGitHub(toAccept.settingsUrl)} className="rounded-full bg-warning/15 px-1.5 text-[10px] leading-4 text-warning transition-[filter] duration-150 hover:brightness-110">
            accept permission
          </button>
        </Tip>
      )}
      {i.suspended && (
        <Tip content="Suspended on GitHub: its repositories can't be read or deployed until it is unsuspended there">
          <span className="rounded-full bg-warning/15 px-1.5 text-[10px] leading-4 text-warning">suspended</span>
        </Tip>
      )}
      <span className="ml-auto text-fg-subtle tabular">
        {i.repoCount} {i.repoCount === 1 ? "repository" : "repositories"} · {i.repositorySelection === "all" ? "all" : "selected"}
      </span>
      <Button size="xs" variant="ghost" iconRight={ExternalLink} onClick={() => openOnGitHub(i.htmlUrl)}>
        Configure
      </Button>
    </li>
  );
}

/** For the setup wizard and anywhere a short pointer is enough. */
export function SourcesLink() {
  return (
    <Link to="/settings" search={{ section: "sources.github" }} className="text-accent hover:underline">
      Settings → GitHub
    </Link>
  );
}
