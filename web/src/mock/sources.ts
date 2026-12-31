// The in-browser GitHub source (?mock=1): one fake GitHub App with two
// installations (a user and an organization) and ~150 repositories. Creating
// the app, connecting an account and granting more repositories all work.
// Dev hook: window.__kildSources.set({ ... }) changes the scenario, e.g.
// set({ canManage: false }), set({ apps: [] }), set({ canUse: false }), set({ webhooksReachable: true }).
// Approve-from-GitHub's permission starts missing (an App made before it was asked for);
// each Check again finishes one step, as if done on GitHub: set({ accessStage: 0 | 1 | 2 }).
// Addresses (D141): the App was made without a webhook; Kild is also served at a
// tunnel name, so "Update URLs" can point the webhook there: set({ hookUrl: "…" }).
import { ApiError } from "@/api/api";
import type { SourcesApi } from "@/sources/api";
import type { Addresses, GitHubApp, GitHubHookView, GitHubRepo, GitHubSources, GitHubURLs, SourceAccess } from "@/sources/types";
import { getSetting } from "@/settings/store";

declare global {
  interface Window {
    __kildSources?: { state: State; set(p: Partial<State>): void };
  }
}

interface State extends GitHubSources {
  repos: GitHubRepo[];
  /** 0: the App lacks checks: write, 1: acme hasn't accepted it, 2: ready. */
  accessStage?: number;
  /** The App's webhook URL on GitHub; "" none. */
  hookUrl?: string;
}

const TUNNEL = "https://kild.acme-tunnel.dev";
const isLocal = (u: string) => /^https?:\/\/(localhost|127\.|10\.|192\.168\.|\[::1\])/.test(u);

/** As core/api/ops_github_urls.go githubURLs, for the mock's one instance. */
function mockUrls(s: State, a: Addresses | undefined, instance: string): GitHubURLs {
  for (const u of [a?.callbackUrl, a?.webhookUrl])
    if (u && !(/^https:\/\/[^/?#\s]+(\/[^?#\s]*)?$/.test(u) || (/^http:\/\/[^/?#\s]+(\/[^?#\s]*)?$/.test(u) && isLocal(u))))
      throw new ApiError(422, "Unusable address", `"${u}" is not an absolute https address. Write it as https://kild.example.com; http works only for a local test address such as http://localhost:8080.`, "bad_address");
  const cb = (a?.callbackUrl || s.callbackUrl || s.publicUrl).replace(/\/+$/, "");
  const wh = (a?.webhookUrl || s.publicUrl).replace(/\/+$/, "");
  const reachable = !isLocal(wh);
  return {
    callbackBase: cb,
    webhookBase: wh,
    homepageUrl: cb,
    redirectUrl: `${cb}/v1/sources/github/callback`,
    setupUrl: `${cb}/settings?section=sources.github`,
    callbackUrls: [`${cb}/v1/sso/github/callback`, ...(cb === s.publicUrl ? [] : [`${s.publicUrl}/v1/sso/github/callback`])],
    webhookUrl: reachable ? `${wh}/webhooks/${instance || "github"}` : "",
    webhooksReachable: reachable,
    choices: [
      { url: TUNNEL, label: "Tunnel: Cloudflare (acme)", source: "tunnel", reach: "internet" },
      { url: s.publicUrl, label: "This address", source: "request", reach: isLocal(s.publicUrl) ? "local" : "internet" },
    ],
  };
}

function access(stage: number): SourceAccess {
  return {
    instanceId: "cmp_github",
    appName: "Kild (acme)",
    permission: "checks: write",
    ready: stage >= 2,
    pending: stage === 0 ? "app" : stage === 1 ? "installations" : "",
    appGranted: stage >= 1,
    appSettingsUrl: "https://github.com/organizations/acme/settings/apps/kild-acme/permissions",
    installations: [
      { id: "101", account: "grace", organization: false, granted: stage >= 1, suspended: false, settingsUrl: "https://github.com/settings/installations/101" },
      { id: "102", account: "acme", organization: true, granted: stage >= 2, suspended: false, settingsUrl: "https://github.com/organizations/acme/settings/installations/102" },
    ],
    checkedAt: new Date().toISOString(),
  };
}

const WORDS = ["web", "api", "shop", "docs", "admin", "auth", "billing", "worker", "cron", "search", "mobile", "infra", "cli", "edge", "notify", "media", "chat", "data", "ml", "status"];
const KINDS = ["", "-service", "-app", "-next", "-go", "-py", "-rs", "-legacy", "-v2", "-ui"];
const DESCS = ["Customer-facing storefront", "Internal admin dashboard", "Public REST API", "Background jobs and queues", "Marketing site", "", "Monorepo: apps/web and apps/api", "Fork of an upstream project", ""];

function seed(): State {
  const now = Date.now();
  const make = (installationId: number, owner: string, n: number, offset: number): GitHubRepo[] =>
    Array.from({ length: n }, (_, i) => {
      const name = `${WORDS[(i + offset) % WORDS.length]}${KINDS[Math.floor((i + offset) / WORDS.length) % KINDS.length]}`;
      return {
        instanceId: "cmp_github",
        installationId,
        id: `${installationId}-${i}`,
        fullName: `${owner}/${name}`,
        owner,
        name,
        ownerAvatarUrl: "",
        private: (i * 7) % 3 !== 0,
        defaultBranch: i % 9 === 4 ? "master" : i % 13 === 6 ? "develop" : "main",
        webUrl: `https://github.com/${owner}/${name}`,
        description: DESCS[i % DESCS.length]!,
        pushedAt: new Date(now - ((i * 37) % 600) * 3_600_000 * (1 + (i % 5))).toISOString(),
        yours: false,
      };
    });
  const repos = [...make(101, "grace", 38, 3), ...make(102, "acme", 112, 0)];
  return {
    canManage: true,
    canUse: true,
    share: "members",
    webhooksReachable: false,
    publicUrl: "http://localhost:8080",
    callbackUrl: "http://localhost:8080",
    hookUrl: "",
    connectUrl: "/v1/sso/sso_github/start?link=true",
    account: null,
    apps: [app(repos)],
    repos,
  };
}

function app(repos: GitHubRepo[]): GitHubApp {
  const count = (id: number) => repos.filter((r) => r.installationId === id).length;
  return {
    instanceId: "cmp_github",
    name: "GitHub (kild-acme)",
    running: true,
    appName: "Kild (acme)",
    slug: "kild-acme",
    owner: "acme",
    htmlUrl: "https://github.com/apps/kild-acme",
    settingsUrl: "https://github.com/organizations/acme/settings/apps/kild-acme",
    installUrl: "https://github.com/apps/kild-acme/installations/new",
    webUrl: "https://github.com",
    repoCount: repos.length,
    installations: [
      { id: 101, account: "grace", accountType: "User", avatarUrl: "", htmlUrl: "https://github.com/settings/installations/101", repositorySelection: "selected", repoCount: count(101), suspended: false },
      { id: 102, account: "acme", accountType: "Organization", avatarUrl: "", htmlUrl: "https://github.com/organizations/acme/settings/installations/102", repositorySelection: "all", repoCount: count(102), suspended: false },
    ],
  };
}

const KEY = "kild.mock.sources";
let state: State | null = null;
let granted = 0;

// Kept for the tab like the rest of the mock, so "Connect" survives its page load.
function load(): State {
  try {
    const v = sessionStorage.getItem(KEY);
    if (v) return JSON.parse(v) as State;
  } catch {
    // no storage (tests, private mode): start from the seed
  }
  return seed();
}
function put(next: State) {
  state = next;
  try {
    sessionStorage.setItem(KEY, JSON.stringify(next));
  } catch {
    // storage full or blocked: the change lasts until reload
  }
}

const wait = () => {
  const lo = getSetting("ui.mock.latency_min");
  const hi = getSetting("ui.mock.latency_max");
  return new Promise((r) => setTimeout(r, lo + Math.random() * Math.max(0, hi - lo)));
};
const pub = (s: State): GitHubSources => {
  const { repos: _, accessStage: stage = 0, hookUrl: _hook, ...rest } = s;
  return structuredClone({ ...rest, apps: rest.apps.map((a) => ({ ...a, access: access(stage) })) });
};

function hookView(s: State, id: string, a: Addresses | undefined): GitHubHookView {
  const want = mockUrls(s, a, id);
  const hook = s.hookUrl ?? "";
  const current = { url: hook, homepageUrl: s.publicUrl, events: hook ? ["push", "pull_request"] : [], settingsUrl: "https://github.com/organizations/acme/settings/apps/kild-acme" };
  return {
    current,
    want,
    webhookDiffers: !!want.webhookUrl && hook !== want.webhookUrl,
    homepageDiffers: current.homepageUrl !== want.homepageUrl,
    noEvents: !hook,
    wantEvents: ["push", "pull_request", "check_suite", "check_run", "status", "workflow_run"],
  };
}

export function mockSources(): SourcesApi {
  state ??= load();
  const s = () => state!;
  if (typeof window !== "undefined")
    // oxlint-disable-next-line no-underscore-dangle -- the documented dev hook name, like window.__kildMock
    window.__kildSources = {
      get state() {
        return s();
      },
      set: (p) => {
        put({ ...s(), ...p });
      },
    };
  return {
    async github(refresh) {
      await wait();
      // Refreshing after "Add repositories…" finds one more repository each time, as if granted on GitHub.
      if (refresh && s().apps.length) {
        granted++;
        const name = `granted-${granted}`;
        const r: GitHubRepo = { ...s().repos[0]!, id: `g-${granted}`, installationId: 101, owner: "grace", name, fullName: `grace/${name}`, webUrl: `https://github.com/grace/${name}`, description: "Just granted on GitHub", pushedAt: new Date().toISOString(), private: true };
        const repos = [r, ...s().repos];
        put({ ...s(), repos, apps: [app(repos)], accessStage: Math.min(2, (s().accessStage ?? 0) + 1) });
      }
      return pub(s());
    },
    async access(refresh) {
      await wait();
      if (!s().apps.length) return [];
      if (refresh) put({ ...s(), accessStage: Math.min(2, (s().accessStage ?? 0) + 1) });
      return [access(s().accessStage ?? 0)];
    },
    async repos() {
      await wait();
      if (!s().apps.length) throw new ApiError(404, "No GitHub App yet", "Nobody has connected GitHub to this instance. An admin can create the GitHub App in Settings → GitHub.", "no_github_app");
      if (!s().canUse)
        throw new ApiError(403, "GitHub repositories aren't shared with you", "sources.github.share is admins for this workspace, so only admins can deploy from GitHub. Ask an admin to set it to members (for the instance or this workspace), or to grant you the g/github component.", "source_not_shared");
      const login = s().account?.login;
      return { items: structuredClone(s().repos).map((r) => ({ ...r, yours: !!login && r.owner === login })), problems: [] };
    },
    async all() {
      await wait();
      const login = s().account?.login;
      const github = s().canUse && s().apps.length ? s().repos : [];
      const others = [
        { instanceId: "cmp_gitlab", component: "g/gitlab", webUrl: "https://gitlab.com", names: ["acme/platform/billing", "acme/platform/ledger", "acme/web"] },
        { instanceId: "cmp_gitea", component: "g/gitea", webUrl: "https://git.acme.dev", names: ["infra/ansible", "infra/dns"] },
      ].flatMap(({ names, webUrl, ...i }) => names.map((fullName) => ({ ...i, fullName, private: fullName !== "acme/web", defaultBranch: "main", webUrl: `${webUrl}/${fullName}`, yours: false, pullRequests: true })));
      return {
        items: [...github.map((r) => ({ ...r, component: "g/github", yours: !!login && r.owner === login, pullRequests: true })).toSorted((a, b) => Number(b.yours) - Number(a.yours) || b.pushedAt.localeCompare(a.pushedAt)), ...others],
        problems: [],
        sources: s().apps.length ? 3 : 2,
      };
    },
    async branches({ q = "" }) {
      await wait();
      const all = ["main", "develop", "fix/login", "release/1.x", ...Array.from({ length: 140 }, (_, i) => `feature/kild-${i + 100}`)];
      const found = all.filter((n) => n.includes(q));
      return { names: found.slice(0, 100), defaultBranch: "main", more: found.length > 100 };
    },
    async manifest(_org, a) {
      await wait();
      if (!s().canManage) throw new ApiError(403, "Only admins can create the GitHub App", "Ask an instance admin to create it in Settings → GitHub.", "forbidden");
      const urls = mockUrls(s(), a, "");
      put({ ...s(), apps: [app(s().repos)], hookUrl: urls.webhookUrl });
      return { postUrl: "mock:", manifest: "{}", state: "mock", webhooksReachable: urls.webhooksReachable, urls };
    },
    async urls(a) {
      await wait();
      return mockUrls(s(), a, "");
    },
    async appUrls(id, a) {
      await wait();
      return hookView(s(), id, a);
    },
    async updateAppUrls(id, a) {
      const want = mockUrls(s(), a, id);
      if (!want.webhookUrl) {
        await wait();
        throw new ApiError(409, "GitHub can't reach that address", `${want.webhookBase} is a local address, so GitHub couldn't deliver webhooks there and Kild keeps polling. Pick a public https address, such as the tunnel ${TUNNEL}.`, "webhook_unreachable");
      }
      await wait();
      put({ ...s(), hookUrl: want.webhookUrl });
      return hookView(s(), id, a);
    },
    async connect({ returnTo }) {
      await wait();
      if (!s().apps.length) throw new ApiError(404, "No GitHub App yet", "An admin can create it in Settings → GitHub.", "no_github_app");
      put({ ...s(), account: { login: "grace", providerId: "sso_github", connectedAt: new Date().toISOString(), hasToken: true } });
      const u = new URL(returnTo || "/", location.origin);
      u.searchParams.set("github", "connected");
      return { url: u.pathname + u.search };
    },
    async disconnect() {
      await wait();
      put({ ...s(), account: null });
    },
    async deleteApp(id, name) {
      await wait();
      const a = s().apps.find((x) => x.instanceId === id);
      if (!a) throw new ApiError(404, "No such component", `${id} doesn't exist any more. Reload the page.`, "not_found");
      if (name !== a.name) throw new ApiError(409, "Confirmation needed", `Send confirm=${a.name} to delete it.`, "confirmation_required");
      put({ ...s(), apps: s().apps.filter((x) => x.instanceId !== id), account: null });
    },
  };
}
