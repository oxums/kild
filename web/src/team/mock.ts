// In-browser team backend for ?mock=1: enough state to click through every
// screen (members, invites, users, quotas, SSO, linked accounts). Mirrors the
// server's main refusals (last_admin, self_change, owner_protected) so the
// error paths can be seen too. Lives only in the session.
import { ApiError } from "@/api/api";
import { mockPasswords, passwordScene } from "@/password/mock";
import type { ComponentGrant, InviteItem, LeftoverUser, Member, SsoIdentity, SsoProviderView, TeamApi, TeamUser, Workspace } from "./api";

const now = () => new Date().toISOString();
const days = (n: number) => new Date(Date.now() + n * 86_400_000).toISOString();
const wait = <T>(v: T) => new Promise<T>((r) => setTimeout(() => r(structuredClone(v)), 120 + Math.random() * 200));
const id = (p: string) => `${p}_${Math.random().toString(36).slice(2, 10)}`;

export function mockTeam(): TeamApi {
  const users: TeamUser[] = [
    { id: "usr_owner", name: "Ada Lovelace", email: "ada@example.com", role: "owner", disabled: false, hasPassword: true, createdAt: days(-90), lastSeenAt: now() },
    { id: "usr_grace", name: "Grace Hopper", email: "grace@example.com", role: "admin", disabled: false, hasPassword: true, createdAt: days(-60), lastSeenAt: days(-1) },
    { id: "usr_linus", name: "Linus T", email: "linus@example.com", role: "user", disabled: false, hasPassword: false, createdAt: days(-20), lastSeenAt: days(-3) },
    { id: "usr_ken", name: "Ken Thompson", email: "ken@example.com", role: "user", disabled: true, hasPassword: true, createdAt: days(-200) },
  ];
  const leftovers: LeftoverUser[] = [
    {
      userId: "usr_alan",
      name: "Alan Turing",
      email: "alan@example.com",
      gitCredentials: 2,
      aiKeys: 1,
      records: [
        { kind: "git_credential", id: "usr_alan:github.com", label: "github.com", hint: "ghp_…9f3a", createdAt: days(-120), lastUsedAt: days(-14) },
        { kind: "git_credential", id: "usr_alan:git.example.com:8443", label: "git.example.com:8443", hint: "glpat-…c1d2", createdAt: days(-80) },
        { kind: "ai_key", id: "usr_alan:openai", label: "openai", createdAt: days(-40) },
      ],
    },
    { userId: "usr_6f2c91d0", gitCredentials: 0, aiKeys: 1, records: [{ kind: "ai_key", id: "usr_6f2c91d0:anthropic", label: "anthropic", createdAt: days(-300) }] },
  ];
  const workspaces: Workspace[] = [{ id: "ws_main", name: "Acme", slug: "acme", personal: false, createdAt: days(-90), updatedAt: days(-1) }];
  const roles: Record<string, Record<string, string>> = { ws_main: { usr_owner: "admin", usr_grace: "member", usr_linus: "deployer" } };
  const invites: InviteItem[] = [
    { id: "inv_1", email: "margaret@example.com", hint: "a1b2", instanceRole: "user", workspaceId: "ws_main", workspaceRole: "member", createdAt: days(-1), createdBy: "usr_owner", expiresAt: days(6), state: "pending", note: "Welcome!" },
    { id: "inv_2", hint: "c3d4", instanceRole: "user", workspaceId: "ws_main", workspaceRole: "viewer", createdAt: days(-9), createdBy: "usr_grace", expiresAt: days(-2), state: "expired" },
  ];
  let providers: SsoProviderView[] = [
    { id: "sso_okta", kind: "oidc", name: "Okta", issuer: "https://acme.okta.com", clientId: "0oa123", hasSecret: true, enabled: true, autoCreate: true, syncRemove: false, mappings: [{ group: "eng", scope: "workspace", workspaceId: "ws_main", role: "deployer" }], allowedDomains: ["example.com"], scopes: ["groups"], redirectUri: `${location.origin}/v1/sso/sso_okta/callback`, createdAt: days(-10), updatedAt: days(-10) },
  ];
  let policy = { ssoOnly: passwordScene.ssoOnly };
  let identities: SsoIdentity[] = [{ providerId: "sso_okta", userId: "usr_owner", subject: "00u1", email: "ada@example.com", hasToken: false, createdAt: days(-10), lastLoginAt: days(-2) }];
  let left = false; // disconnected from the main instance (?signin=on)
  let met = false; // somebody made themselves an account through it
  const signIn = () => import("@/peers/signin/mock").then((m) => m.mockSignIn());
  const mainName = () => signIn().then((m) => m.name());
  const grants: Record<string, ComponentGrant[]> = {};
  const me = "usr_owner";
  const gib = 1024 ** 3;

  const members = (wsId: string): Member[] =>
    Object.entries(roles[wsId] ?? {}).map(([uid, role]) => {
      const u = users.find((x) => x.id === uid)!;
      return { userId: uid, name: u.name, email: u.email, avatarUrl: u.avatarUrl, role, scope: "workspace", scopeId: wsId, since: u.createdAt, lastSeenAt: u.lastSeenAt, instanceRole: u.role, disabled: u.disabled };
    });
  const owned = (uid: string) => ({ gitCredentials: uid === "usr_grace" ? 2 : uid === "usr_linus" ? 1 : 0, aiKeys: uid === "usr_grace" ? 1 : 0 });
  const lastAdmin = (wsId: string, uid: string, role?: string) => roles[wsId]?.[uid] === "admin" && role !== "admin" && Object.values(roles[wsId] ?? {}).filter((r) => r === "admin").length === 1;
  const refuse = (status: number, code: string, title: string, detail: string) => Promise.reject(new ApiError(status, title, detail, code));
  const discovery = (issuer: string) => ({ issuer, authorizationEndpoint: `${issuer}/authorize`, tokenEndpoint: `${issuer}/token`, jwksUri: `${issuer}/keys`, codeChallengeMethods: ["S256"], authorizationResponseIssParameterSupported: true, redirectUri: "" });

  return {
    ...mockPasswords(users),
    workspaces: () => wait(workspaces),
    members: (_s, wsId) => wait(members(wsId)),
    setMember: (_s, wsId, uid, role) => {
      if (lastAdmin(wsId, uid, role)) return refuse(409, "last_admin", "A workspace needs an admin", "This is the only admin. Make someone else admin first.");
      (roles[wsId] ??= {})[uid] = role;
      return wait({ userId: uid, role, scope: "workspace", scopeId: wsId, createdAt: now() });
    },
    removeMember: (_s, wsId, uid) => {
      if (lastAdmin(wsId, uid)) return refuse(409, "last_admin", "A workspace needs an admin", "This is the only admin. Make someone else admin first.");
      delete roles[wsId]?.[uid];
      return wait(undefined);
    },
    users: async () => {
      if (!met && (await signIn()).accounts()) users.push({ id: "usr_dennis", name: "Dennis Ritchie", email: "dennis@shop.example", role: "user", disabled: false, hasPassword: true, addressUnchecked: true, createdAt: days(-2), lastSeenAt: days(-2) });
      met = true;
      return wait(users.map((u) => ({ ...u, passwordOff: policy.ssoOnly && u.role !== "owner" })));
    },
    updateUser: async (uid, { addressChecked, ...patch }) => {
      const u = users.find((x) => x.id === uid)!;
      if (uid === me) return refuse(409, "self_change", "You cannot change your own account here", "Ask another admin to change your role or disable your account.");
      if (u.role === "owner") return refuse(403, "owner_protected", "The owner cannot be changed", "The instance owner cannot be demoted, disabled or deleted.");
      Object.assign(u, patch);
      if (addressChecked) {
        delete u.addressUnchecked;
        (await signIn()).checked();
      }
      return wait(u);
    },
    userOwned: (uid) => wait(owned(uid)),
    deleteUser: (uid, _email, keep) => {
      const u = users.splice(users.findIndex((x) => x.id === uid), 1)[0]!;
      if (u.addressUnchecked) void signIn().then((m) => m.checked());
      const n = owned(uid);
      const records: LeftoverUser["records"] = [
        ...(keep?.gitCredentials ? ["github.com", "gitlab.com"].slice(0, n.gitCredentials).map((h) => ({ kind: "git_credential" as const, id: `${uid}:${h}`, label: h, hint: "ghp_…77aa", createdAt: days(-30) })) : []),
        ...(keep?.aiKeys && n.aiKeys ? [{ kind: "ai_key" as const, id: `${uid}:openai`, label: "openai", createdAt: days(-12) }] : []),
      ];
      if (records.length) leftovers.push({ userId: uid, name: u.name, email: u.email, gitCredentials: records.filter((r) => r.kind === "git_credential").length, aiKeys: records.filter((r) => r.kind === "ai_key").length, records });
      return wait(undefined);
    },
    leftovers: () => wait(leftovers),
    deleteLeftovers: (uid) => {
      leftovers.splice(leftovers.findIndex((x) => x.userId === uid), 1);
      return wait(undefined);
    },
    deleteLeftover: (uid, kind, rid) => {
      const i = leftovers.findIndex((x) => x.userId === uid);
      const o = leftovers[i];
      if (!o?.records.some((r) => r.id === rid)) return refuse(404, "not_found", "No such leftover", "It was deleted already. Reload the list.");
      o.records = o.records.filter((r) => r.id !== rid);
      if (kind === "git_credential") o.gitCredentials--;
      else o.aiKeys--;
      if (!o.records.length) leftovers.splice(i, 1);
      return wait(undefined);
    },
    invites: () => wait(invites),
    createInvite: (input) => {
      const inv: InviteItem = { id: id("inv"), hint: Math.random().toString(36).slice(2, 6), instanceRole: input.instanceRole ?? "user", ...input, createdAt: now(), createdBy: me, expiresAt: input.expiresAt ?? days(7), state: "pending" };
      invites.unshift(inv);
      const secret = `kild_inv_${crypto.randomUUID().replaceAll("-", "")}`;
      return wait({ invite: inv, secret, url: `${location.origin}/invite#token=${secret}`, emailed: false });
    },
    revokeInvite: (iid) => {
      const inv = invites.find((x) => x.id === iid)!;
      Object.assign(inv, { state: "revoked", revokedAt: now() });
      return wait(undefined);
    },
    inspectInvite: (token) =>
      token.endsWith("gone")
        ? wait({ id: "inv_x", state: "expired", expiresAt: days(-1), instanceRole: "user", invitedBy: "Grace Hopper", accountExists: false, ssoOnly: false })
        : wait({ id: "inv_1", state: "pending", email: undefined, expiresAt: days(6), instanceRole: "user", invitedBy: "Grace Hopper", workspaceId: "ws_main", workspaceName: "Acme", workspaceRole: "deployer", note: "Welcome aboard!", accountExists: false, ssoOnly: policy.ssoOnly }),
    acceptInvite: () => refuse(501, "mock", "Not in mock mode", "Accepting an invite needs a real server: run `kild server` and open the link there."),
    grants: (cid) => wait(grants[cid] ?? []),
    setGrants: (cid, subjects) => wait((grants[cid] = subjects.map((s) => ({ instanceId: cid, subjectKind: s.kind, subjectId: s.id, createdAt: now() })))),
    quota: (wsId) =>
      wait({
        workspaceId: wsId,
        dims: [
          { dim: "cpu", title: "CPU", unit: "vCPU" },
          { dim: "memory", title: "Memory", unit: "bytes" },
          { dim: "replicas", title: "Replicas" },
          { dim: "services", title: "Services" },
          { dim: "volumes", title: "Volumes" },
          { dim: "gpus", title: "GPUs" },
          { dim: "volume_bytes", title: "Volume storage", unit: "bytes" },
        ],
        usage: { cpu: 3.5, memory: 6 * gib, replicas: 7, services: 9, volumes: 2, gpus: 3, volume_bytes: 30 * gib },
        limits: { cpu: 4, memory: 16 * gib, replicas: 0, services: 10, volumes: 0, gpus: 4, volume_bytes: 50 * gib },
        projects: {},
      }),
    setLimit: () => wait(undefined),
    resetLimit: () => wait(undefined),
    ssoOptions: async () => wait({ main: await mainName(), providers: providers.filter((p) => p.enabled).map((p) => ({ id: p.id, kind: p.kind, name: p.name })), ssoOnly: policy.ssoOnly, passwordMail: passwordScene.mails }),
    providers: () => wait(providers),
    createProvider: (b) => {
      const p: SsoProviderView = { ...b, id: id("sso"), autoCreate: !!b.autoCreate, syncRemove: !!b.syncRemove, mappings: b.mappings ?? [], hasSecret: !!b.clientSecret, redirectUri: "", createdAt: now(), updatedAt: now() };
      p.redirectUri = `${location.origin}/v1/sso/${b.kind === "github" ? "github" : p.id}/callback`;
      providers = [...providers, p];
      return wait(p);
    },
    updateProvider: (pid, b) => {
      const old = providers.find((p) => p.id === pid)!;
      const p = { ...old, ...b, autoCreate: !!b.autoCreate, syncRemove: !!b.syncRemove, mappings: b.mappings ?? [], hasSecret: old.hasSecret || !!b.clientSecret, updatedAt: now() };
      providers = providers.map((x) => (x.id === pid ? p : x));
      return wait(p);
    },
    deleteProvider: (pid) => {
      providers = providers.filter((p) => p.id !== pid);
      return wait(undefined);
    },
    testProvider: (pid) => wait(discovery(providers.find((p) => p.id === pid)?.issuer ?? "https://github.com")),
    discover: (issuer) => (issuer.startsWith("https://") ? wait(discovery(issuer)) : refuse(502, "sso_discovery_failed", "Discovery failed", "The issuer must be an https:// URL, e.g. https://accounts.google.com.")),
    policy: () => wait(policy),
    setPolicy: (on) => (on ? refuse(409, "sso_session_required", "Sign in with SSO first", "You signed in with a password. Connect your provider under Team → Linked accounts, sign out, sign in with it, then turn SSO-only on. This proves that the provider works, so nobody gets locked out.") : wait((policy = { ssoOnly: false }))),
    identities: async () => wait([...((await mainName()) && !left ? [{ providerId: "main", userId: me, subject: me, email: "ada@shop.example", hasToken: false, createdAt: days(-24), lastLoginAt: days(-9) }] : []), ...identities]),
    unlink: (pid) => {
      left ||= pid === "main";
      identities = identities.filter((i) => i.providerId !== pid);
      return wait(undefined);
    },
  };
}
