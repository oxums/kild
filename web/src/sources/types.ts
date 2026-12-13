// The GitHub source contract (core/api/ops_sources*.go): one GitHub App per
// instance, created by an admin, used by everyone the share setting allows.

export interface GitHubSources {
  /** Admin: may create and delete apps. */
  canManage: boolean;
  /** May list and deploy repositories (sources.github.share). */
  canUse: boolean;
  share: "members" | "admins" | "grants";
  /** False: GitHub can't reach build.public_url, so Kild polls for pushes instead of getting webhooks. */
  webhooksReachable: boolean;
  /** The address GitHub would use. */
  publicUrl: string;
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
}
