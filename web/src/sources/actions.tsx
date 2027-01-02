// What the GitHub source screens do: create the app (GitHub's manifest flow),
// grant repositories, connect an account, delete. Shared by Settings → GitHub,
// the setup wizard, the repo picker and the command palette.
//
// Research: GitHub, "Registering a GitHub App from a manifest" (form POST of
// one `manifest` field to /settings/apps/new or /organizations/<org>/settings/apps/new,
// state against CSRF, GitHub asks to confirm the name); Coolify's "Register with
// GitHub" then "Update Repositories"; Vercel's "Configure GitHub App" link next to
// its repo search and its advice to search again after granting access, which
// here happens by itself when the window regains focus.
import { FolderGit2, KeyRound, Link2, Plug, ShieldAlert, ShieldCheck } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { errorText } from "@/panel/ops";
import { mayLeave } from "@/peers/signin/again";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { sources } from "./api";
import { openCreateApp, openUpdateUrls } from "./AppUrls";
import { checkAccessAgain, refreshGitHub, sk } from "./queries";
import type { Addresses, GitHubApp, GitHubRepoList, GitHubSources } from "./types";

/** Posts GitHub's app-manifest form in this tab, with the chosen addresses (Create GitHub App dialog, AppUrls.tsx). The server's callback stores the app, then sends the admin on to install it. */
export async function createGitHubApp(org?: string, addrs?: Addresses, isPublic?: boolean) {
  let m;
  try {
    m = await sources.manifest(org?.trim() || undefined, addrs, isPublic);
  } catch (err) {
    toast({ tone: "danger", title: "Couldn't start creating the GitHub App", description: errorText(err) });
    return;
  }
  // The in-browser demo backend makes the app itself: there is no GitHub to post to.
  if (m.postUrl.startsWith("mock:")) {
    await refreshGitHub().catch(() => {});
    toast({ tone: "success", title: "GitHub App created", description: "Demo data: a fake app with two installations." });
    return;
  }
  const form = document.createElement("form");
  form.method = "post";
  form.action = m.postUrl;
  form.style.display = "none";
  const input = document.createElement("input");
  input.type = "hidden";
  input.name = "manifest";
  input.value = m.manifest;
  form.append(input);
  document.body.append(form);
  form.submit();
}

const open = (url: string) => window.open(url, "_blank", "noopener,noreferrer");

/**
 * Opens the app's install page in a new tab (another account, an organization, or more
 * repositories). When this window regains focus the list is read again past the cache,
 * and a toast says what changed. Nothing did: most likely the App is private, and GitHub offers a private
 * App only to its owner (docs.github.com: "Making a GitHub App public or private"), so the toast leads to the switch.
 */
export function addRepositories(app: Pick<GitHubApp, "installUrl" | "problem" | "settingsUrl" | "owner" | "installations">, projectId?: string) {
  // An app the server couldn't read has no install link: window.open("") would show about:blank.
  if (!/^https?:\/\//.test(app.installUrl)) {
    toast({
      tone: "danger",
      title: "Couldn't open GitHub's install page",
      description:
        app.problem ??
        "Kild couldn't read this GitHub App, so it has no install link. Open Components, check that the GitHub source instance is running, and fix its App ID and private key.",
    });
    return;
  }
  open(app.installUrl);
  const before = repoTotal();
  const accounts = app.installations.length;
  const back = () => {
    window.removeEventListener("focus", back);
    void refreshGitHub(projectId)
      .then((s) => {
        const n = repoTotal() - before;
        const now = s.apps.find((a) => a.installUrl === app.installUrl)?.installations.length ?? accounts;
        if (n === 0 && now === accounts && accounts > 0)
          toast({
            title: "No new repositories yet",
            description: `Did GitHub only offer ${app.owner || "one account"}? The App is private. Choose "Make public" under Advanced, then try again.`,
            action: { label: "Open Advanced", onClick: () => open(`${app.settingsUrl}/advanced`) },
          });
        if (n > 0) toast({ tone: "success", title: `${n} new ${n === 1 ? "repository" : "repositories"} from GitHub` });
      })
      .catch(() => {});
  };
  window.addEventListener("focus", back);
}

function repoTotal() {
  const lists = queryClient.getQueriesData<GitHubRepoList>({ queryKey: ["sources", "github", "repos"] });
  const n = Math.max(0, ...lists.map(([, d]) => d?.items.length ?? 0));
  return n || (queryClient.getQueryData<GitHubSources>(sk.github)?.apps.reduce((t, a) => t + a.repoCount, 0) ?? 0);
}

export function openOnGitHub(url: string) {
  open(url);
}

export async function refreshApps() {
  try {
    await refreshGitHub();
    toast({ title: "Read GitHub again", tone: "success", duration: 1600 });
  } catch (err) {
    toast({ tone: "danger", title: "Couldn't read GitHub", description: errorText(err) });
  }
}

/** Removes the app from Kild after typing its slug; it stays on GitHub until deleted there. */
export async function deleteGitHubApp(app: GitHubApp) {
  const ok = await confirm({
    title: `Remove the GitHub App “${app.appName || app.slug}” from Kild?`,
    body: (
      <>
        Services from its repositories stop deploying on push, and nobody can pick its repositories any more. This only removes it from Kild: the app and its installations
        stay on GitHub until you{" "}
        <a href={app.settingsUrl} target="_blank" rel="noreferrer" className="text-accent hover:underline">
          delete it in its GitHub settings
        </a>
        .
      </>
    ),
    confirmLabel: "Remove app",
    danger: true,
    typeToConfirm: app.slug || app.name,
  });
  if (!ok) return;
  try {
    await sources.deleteApp(app.instanceId, app.name);
  } catch (err) {
    toast({ tone: "danger", title: "Couldn't remove the GitHub App", description: errorText(err) });
    return;
  }
  queryClient.setQueryData<GitHubSources>(sk.github, (s) => s && { ...s, apps: s.apps.filter((a) => a.instanceId !== app.instanceId) });
  void queryClient.invalidateQueries({ queryKey: ["sources"] });
  toast({ tone: "success", title: `Removed “${app.appName || app.slug}”`, description: "It is still on GitHub.", action: { label: "Delete on GitHub", onClick: () => open(app.settingsUrl) } });
}

/** Sends the browser to GitHub to connect this user's account; GitHub comes back here with ?github=connected. */
/** One "Connect GitHub" for all of Kild: single sign-on's link flow with the instance's GitHub App. */
export async function connectGitHub() {
  try {
    const s = cached() ?? (await sources.github());
    if (!s.connectUrl) {
      toast({
        tone: "danger",
        title: "GitHub sign-in isn't set up yet",
        description: s.apps.length
          ? "Connecting your account uses GitHub sign-in. An admin turns it on in Team → Single sign-on → Add provider → GitHub, picking this GitHub App."
          : "No GitHub App is connected yet. An admin creates one in Settings → GitHub, then turns on GitHub sign-in in Team → Single sign-on.",
      });
      return;
    }
    if (!(await mayLeave())) return;
    const back = new URL(location.href);
    back.searchParams.set("github", "connected");
    const { url } = await sources.connect({ connectUrl: s.connectUrl, returnTo: back.pathname + back.search });
    location.assign(url);
  } catch (err) {
    toast({ tone: "danger", title: "Couldn't connect your GitHub account", description: errorText(err) });
  }
}

export async function disconnectGitHub(login: string, providerId: string) {
  const ok = await confirm({
    title: `Disconnect @${login}?`,
    body: "Kild unlinks your GitHub account, so you can no longer sign in with GitHub. Deploys keep working: they use the GitHub App, not your account. Your repositories just stop being listed first.",
    confirmLabel: "Disconnect",
    danger: true,
  });
  if (!ok) return;
  try {
    await sources.disconnect(providerId);
  } catch (err) {
    toast({ tone: "danger", title: "Couldn't disconnect GitHub", description: errorText(err) });
    return;
  }
  queryClient.setQueryData<GitHubSources>(sk.github, (s) => s && { ...s, account: null });
  void queryClient.invalidateQueries({ queryKey: ["sources"] });
  toast({ tone: "success", title: `Disconnected @${login}` });
}

/** After GitHub's round trip the URL carries ?github=connected or ?github_error=…: say so once, then drop it. */
export function takeGitHubReturn() {
  const u = new URL(location.href);
  const ok = u.searchParams.get("github");
  const bad = u.searchParams.get("github_error");
  if (!ok && bad === null) return;
  if (bad !== null) toast({ tone: "danger", title: "GitHub didn't connect", description: bad || "GitHub sent you back without saying why. Try again; if it keeps failing, check the app's callback URL in its GitHub settings." });
  else if (ok === "connected") toast({ tone: "success", title: "GitHub connected", description: "Your repositories are listed first when you add one." });
  else if (ok === "installed") toast({ tone: "success", title: "GitHub App installed", description: "Its repositories are ready to pick in Add → GitHub repository." });
  u.searchParams.delete("github");
  u.searchParams.delete("github_error");
  router.history.replace(u.pathname + u.search + u.hash);
  void queryClient.invalidateQueries({ queryKey: ["sources"] });
}

const settings = () => void router.navigate({ to: "/settings", search: { section: "sources.github" } });
const cached = () => queryClient.getQueryData<GitHubSources>(sk.github);

registerActions([
  {
    id: "sources.github.create",
    title: "Create GitHub App…",
    group: "Sources",
    icon: FolderGit2,
    keywords: ["github", "connect", "repositories", "private", "source", "app", "webhooks"],
    disabled: () => (cached() && !cached()!.canManage ? "Only admins can create the GitHub App" : false),
    run: () => openCreateApp(),
  },
  {
    id: "sources.github.urls",
    title: "Update GitHub App URLs…",
    group: "Sources",
    icon: Link2,
    keywords: ["github", "webhook", "callback", "redirect", "setup", "url", "address", "tunnel", "public url"],
    disabled: () => {
      const s = cached();
      if (s && !s.canManage) return "Only admins can change the GitHub App's URLs";
      return s && s.apps.length === 0 ? "No GitHub App yet: create one first" : false;
    },
    run: () => {
      const apps = cached()?.apps ?? [];
      if (apps.length === 1) openUpdateUrls(apps[0]!);
      else settings();
    },
  },
  {
    id: "sources.github.connect",
    title: () => (cached()?.account ? `Connected to GitHub as @${cached()!.account!.login}` : "Connect your GitHub account…"),
    group: "Sources",
    icon: Plug,
    keywords: ["github", "sign in", "account", "oauth", "login"],
    disabled: () => (cached()?.account ? "Already connected: disconnect in Settings → GitHub" : false),
    run: () => connectGitHub(),
  },
  { id: "sources.github.settings", title: "Open GitHub settings", group: "Sources", icon: KeyRound, keywords: ["github", "sources", "app", "installations"], run: settings },
  {
    id: "sources.github.access.fix",
    title: "Fix approve from GitHub…",
    group: "Sources",
    icon: ShieldAlert,
    keywords: ["github", "permission", "checks", "approve", "approval", "check run", "accept", "installation"],
    disabled: () => {
      const apps = cached()?.apps ?? [];
      return apps.length > 0 && apps.every((a) => a.access?.ready) ? "Approve from GitHub already works: every App has checks: write" : false;
    },
    run: settings,
  },
  {
    id: "sources.github.access.check",
    title: "Check approve-from-GitHub permission again",
    group: "Sources",
    icon: ShieldCheck,
    keywords: ["github", "permission", "checks", "recheck", "refresh", "approve"],
    run: () => checkAccessAgain(),
  },
]);

// Runs once when the shell loads (this module is imported by shell/actions.ts).
if (typeof window !== "undefined") queueMicrotask(takeGitHubReturn);
