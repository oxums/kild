// The GitHub source contract (core/api/ops_sources*.go): one GitHub App per
// instance, created by an admin, used by everyone the share setting allows.

export interface GitHubSources {
  /** Admin: may create and delete apps. */
  canManage: boolean;
  /** May list and deploy repositories (sources.github.share). */
  canUse: boolean;
  share: "members" | "admins" | "grants";
  /** False: forges can't reach the webhook address (build.webhook_url, else build.public_url), so Kild polls for pushes instead of getting webhooks. */
  webhooksReachable: boolean;
  /** The webhook address in effect: forges deliver to `${publicUrl}/webhooks/<instance>`. */
  publicUrl: string;
  /** The callback address in effect (build.callback_url, else build.public_url, else this address). */
  callbackUrl: string;
  apps: GitHubApp[];
  /** This user's GitHub account, linked through single sign-on. */
  account: GitHubAccount | null;
  /** Opens single sign-on's link flow; empty until an admin adds GitHub sign-in (Team → Single sign-on). */
  connectUrl: string;
}

export interface GitHubInstallation {
  id: number;
  account: string;
  accountType: "User" | "Organization";
  avatarUrl: string;
  htmlUrl: string;
  repositorySelection: "all" | "selected";
  repoCount: number;
  suspended: boolean;
}

export interface GitHubApp {
  instanceId: string;
  name: string;
  running: boolean;
  /** Why the app could not be read, with the fix. */
  problem?: string;
  appName: string;
  slug: string;
  owner: string;
  htmlUrl: string;
  settingsUrl: string;
  installUrl: string;
  webUrl: string;
  repoCount: number;
  installations: GitHubInstallation[];
  /** Whether approve-from-GitHub works (the App's checks: write permission); null when unknown. */
  access?: SourceAccess | null;
}

/** One installation's step 2: it accepted the App's new permission (core/gates SourceAccess). */
export interface InstallationAccess {
  id: string;
  account: string;
  organization: boolean;
  granted: boolean;
  suspended: boolean;
  /** Where an owner of the account accepts new permissions. */
  settingsUrl: string;
}

/**
 * Whether a source's forge lets Kild put Approve and Reject buttons on commits
 * (GET /v1/sources/access; live: source.access on the instance topic).
 */
export interface SourceAccess {
  instanceId: string;
  appName: string;
  /** As the forge names it: "checks: write". */
  permission: string;
  ready: boolean;
  /** The step left: the App's owner adds it ("app"), installations accept it ("installations"). */
  pending: "app" | "installations" | "";
  appGranted: boolean;
  /** Step 1: the App's permissions page. */
  appSettingsUrl: string;
  installations: InstallationAccess[];
  /** What is wrong, why, and the steps, as one message. */
  help?: string;
  /** GitHub couldn't be asked: what, why, the fix. */
  error?: string;
  checkedAt: string;
}

export interface GitHubAccount {
  login: string;
  /** The sign-in provider it is linked through (unlink: DELETE /v1/me/identities/{providerId}). */
  providerId: string;
  connectedAt: string;
  /** Kild can read GitHub as you, so your repositories are listed first. */
  hasToken: boolean;
}

export interface GitHubRepo {
  instanceId: string;
  installationId: number;
  id: string;
  fullName: string;
  owner: string;
  name: string;
  ownerAvatarUrl: string;
  private: boolean;
  defaultBranch: string;
  webUrl: string;
  description: string;
  pushedAt: string;
  /** The connected account can push to it. */
  yours: boolean;
}

export interface GitHubRepoList {
  items: GitHubRepo[];
  /** Installations that couldn't be read, one sentence each (the rest are listed). */
  problems: string[];
}

export interface GitHubManifest {
  postUrl: string;
  manifest: string;
  state: string;
  webhooksReachable: boolean;
  urls: GitHubURLs;
}

/** An address this server is known at (GitHubURLs.choices). */
export interface AddressChoice {
  url: string;
  label: string;
  source: "build.public_url" | "server.public_url" | "tunnel" | "request" | "browser";
  /** Who can reach it; webhooks need internet. */
  reach: "internet" | "tailnet" | "local";
}

/** The addresses a GitHub App is given (GET /v1/sources/github/urls). */
export interface GitHubURLs {
  callbackBase: string;
  webhookBase: string;
  homepageUrl: string;
  redirectUrl: string;
  setupUrl: string;
  callbackUrls: string[];
  /** Empty: the webhook address isn't public, so the App gets no webhook and Kild polls. */
  webhookUrl: string;
  webhooksReachable: boolean;
  choices: AddressChoice[];
}

/** The chosen addresses; empty means the setting. */
export interface Addresses {
  callbackUrl?: string;
  webhookUrl?: string;
}

/** An existing App's addresses on GitHub against the configured ones (GET /v1/sources/github/{instance}/urls). */
export interface GitHubHookView {
  current: { url: string; homepageUrl: string; events: string[]; settingsUrl: string };
  want: GitHubURLs;
  webhookDiffers: boolean;
  homepageDiffers: boolean;
  /** The App's webhook was off when it was created: tick Active on GitHub and subscribe to wantEvents. */
  noEvents: boolean;
  wantEvents: string[];
}
