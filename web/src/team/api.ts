// The teams REST seam (core/api/ops_team.go, ops_sso.go): members, instance
// users, invites, component grants, quotas and single sign-on. Live: the
// OpenAPI-generated sdk on its own client, configured like api/http.ts (cookie
// session, an Idempotency-Key on every POST, RFC 9457 problems → ApiError so
// screens show the server's what/why/fix). Mock (?mock=1): ./mock.ts, loaded
// on first use so the live bundle never carries it.
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import { createClient, createConfig } from "@/gen/api/client";
import * as sdk from "@/gen/api/sdk.gen";
import type {
  AcceptInBody,
  ComponentGrant,
  Discovery,
  GroupMapping,
  InviteItem,
  InviteOutBody,
  InviteView,
  LeftoverRecord,
  LeftoverUser,
  Member,
  Membership,
  PasswordChangeInBody,
  PasswordChangeOutBody,
  PasswordLinkOutBody,
  PasswordLinkView,
  PasswordUseOutBody,
  PublicOutBody,
  QuotaReport,
  SessionView,
  SsoIdentity,
  SsoPolicy,
  SsoProviderBody,
  SsoProviderView,
  Subject,
  TeamUser,
  TeamUserOwned,
  Workspace,
} from "@/gen/api/types.gen";

export type { ComponentGrant, Discovery, GroupMapping, InviteItem, InviteOutBody, InviteView, LeftoverRecord, LeftoverUser, Member, PasswordLinkView, PublicOutBody, QuotaReport, SsoIdentity, SsoPolicy, SsoProviderBody, SsoProviderView, Subject, TeamUser, TeamUserOwned, Workspace };

export type MemberScope = "workspace" | "project";
export type LimitScope = "instance" | "workspace" | "project";

export interface InviteInput {
  email?: string;
  instanceRole?: "admin" | "user";
  workspaceId?: string;
  workspaceRole?: "admin" | "member" | "deployer" | "viewer";
  projectId?: string;
  projectRole?: "owner" | "editor" | "deployer" | "viewer";
  note?: string;
  expiresAt?: string;
}

/** addressChecked: an admin's word that the person with this address made the account (addressUnchecked). */
export interface UserPatch {
  role?: "admin" | "user";
  disabled?: boolean;
  addressChecked?: true;
}

export interface TeamApi {
  workspaces(): Promise<Workspace[]>;
  members(scope: MemberScope, id: string): Promise<Member[]>;
  setMember(scope: MemberScope, id: string, userId: string, role: string): Promise<Membership>;
  removeMember(scope: MemberScope, id: string, userId: string): Promise<void>;

  /** Every instance user (all pages; admins only). */
  users(): Promise<TeamUser[]>;
  updateUser(id: string, patch: UserPatch): Promise<TeamUser>;
  /** How many git credentials and AI keys deleting the user deletes (D309). */
  userOwned(id: string): Promise<TeamUserOwned>;
  /** `email` must be the user's email (typed confirmation). Their git credentials and AI keys go too unless kept. */
  deleteUser(id: string, email: string, keep?: { gitCredentials?: boolean; aiKeys?: boolean }): Promise<void>;
  /** Records deleted users left because they were kept (D311). */
  leftovers(): Promise<LeftoverUser[]>;
  deleteLeftovers(userId: string): Promise<void>;
  deleteLeftover(userId: string, kind: LeftoverRecord["kind"], id: string): Promise<void>;

  invites(workspaceId?: string): Promise<InviteItem[]>;
  createInvite(input: InviteInput): Promise<InviteOutBody>;
  revokeInvite(id: string): Promise<void>;
  inspectInvite(token: string): Promise<InviteView>;
  acceptInvite(body: AcceptInBody): Promise<SessionView>;

  /** Without current: a first password, in a session that has just signed in (Session.firstPasswordUntil). */
  changePassword(body: PasswordChangeInBody): Promise<PasswordChangeOutBody>;
  /** A link with which somebody sets a new password. send: it is mailed, and url is missing. */
  createPasswordLink(userId: string, send: boolean): Promise<PasswordLinkOutBody>;
  revokePasswordLink(userId: string): Promise<void>;
  /** From the sign-in page. It says nothing about whether there is such an account. */
  requestPasswordLink(email: string): Promise<void>;
  inspectPasswordLink(token: string): Promise<PasswordLinkView>;
  usePasswordLink(token: string, password: string): Promise<PasswordUseOutBody>;

  grants(componentId: string): Promise<ComponentGrant[]>;
  setGrants(componentId: string, subjects: Subject[]): Promise<ComponentGrant[]>;

  quota(workspaceId: string): Promise<QuotaReport>;
  /** PUT /v1/config/{scope}/{key}?id=: a quota limit (0 = unlimited). */
  setLimit(scope: LimitScope, id: string, key: string, value: number): Promise<void>;
  /** DELETE /v1/config/{scope}/{key}?id=: back to the inherited limit. */
  resetLimit(scope: LimitScope, id: string, key: string): Promise<void>;

  ssoOptions(): Promise<PublicOutBody>;
  providers(): Promise<SsoProviderView[]>;
  createProvider(body: SsoProviderBody): Promise<SsoProviderView>;
  updateProvider(id: string, body: SsoProviderBody): Promise<SsoProviderView>;
  deleteProvider(id: string): Promise<void>;
  testProvider(id: string): Promise<Discovery>;
  discover(issuer: string): Promise<Discovery>;
  policy(): Promise<SsoPolicy>;
  setPolicy(ssoOnly: boolean): Promise<SsoPolicy>;
  identities(): Promise<SsoIdentity[]>;
  unlink(providerId: string): Promise<void>;
}

// ---- live ----

function createLive(): TeamApi {
  const client = createClient(createConfig({ baseUrl: "", credentials: "include", throwOnError: true }));
  client.interceptors.request.use((req) => {
    req.headers.set("Accept", "application/json, application/problem+json");
    if (req.method === "POST" && !req.headers.has("Idempotency-Key")) req.headers.set("Idempotency-Key", crypto.randomUUID());
    return req;
  });
  client.interceptors.error.use((err, res) => toApiError(err, res));
  const o = { client, throwOnError: true } as const;
  const member = (id: string, userId: string) => ({ ...o, path: { id, userId } });

  return {
    async workspaces() {
      const out: Workspace[] = [];
      let after: string | undefined;
      // shortcut: pages until done; fine for instances with hundreds of workspaces, add a picker search if that grows.
      do {
        const { data } = await sdk.listWorkspaces({ ...o, query: { after } });
        out.push(...(data.items ?? []));
        after = data.next || undefined;
      } while (after);
      return out;
    },
    members: async (scope, id) => ((scope === "workspace" ? await sdk.listWorkspaceMembers({ ...o, path: { id } }) : await sdk.listProjectMembers({ ...o, path: { id } })).data ?? []),
    setMember: async (scope, id, userId, role) =>
      (scope === "workspace" ? await sdk.setWorkspaceMember({ ...member(id, userId), body: { role } }) : await sdk.setProjectMember({ ...member(id, userId), body: { role } })).data as Membership,
    removeMember: async (scope, id, userId) =>
      void (scope === "workspace"
        ? await sdk.removeWorkspaceMember({ ...member(id, userId), query: { confirm: true } })
        : await sdk.removeProjectMember({ ...member(id, userId), query: { confirm: true } })),

    async users() {
      const out: TeamUser[] = [];
      let after: string | undefined;
      do {
        const { data } = await sdk.listTeamUsers({ ...o, query: { after } });
        out.push(...(data.items ?? []));
        after = data.next || undefined;
      } while (after);
      return out;
    },
    updateUser: async (id, patch) => (await sdk.updateTeamUser({ ...o, path: { id }, body: patch })).data,
    userOwned: async (id) => (await sdk.getTeamUserOwned({ ...o, path: { id } })).data,
    deleteUser: async (id, email, keep) =>
      void (await sdk.deleteTeamUser({ ...o, path: { id }, query: { confirm: email, keepGitCredentials: keep?.gitCredentials, keepAiKeys: keep?.aiKeys } })),
    leftovers: async () => (await sdk.listTeamLeftovers(o)).data.users,
    deleteLeftovers: async (userId) => void (await sdk.deleteTeamLeftovers({ ...o, path: { userId } })),
    deleteLeftover: async (userId, kind, id) => void (await sdk.deleteTeamLeftover({ ...o, path: { userId, kind, id } })),

    invites: async (workspaceId) => (await sdk.listInvites({ ...o, query: workspaceId ? { workspaceId } : undefined })).data ?? [],
    createInvite: async (input) => (await sdk.createInvite({ ...o, body: input })).data,
    revokeInvite: async (id) => void (await sdk.revokeInvite({ ...o, path: { id } })),
    inspectInvite: async (token) => (await sdk.inspectInvite({ ...o, body: { token } })).data as InviteView,
    acceptInvite: async (body) => (await sdk.acceptInvite({ ...o, body })).data,

    changePassword: async (body) => (await sdk.changePassword({ ...o, body })).data,
    createPasswordLink: async (id, send) => (await sdk.createPasswordLink({ ...o, path: { id }, body: { send } })).data,
    revokePasswordLink: async (id) => void (await sdk.revokePasswordLink({ ...o, path: { id } })),
    requestPasswordLink: async (email) => void (await sdk.requestPasswordLink({ ...o, body: { email } })),
    inspectPasswordLink: async (token) => (await sdk.inspectPasswordLink({ ...o, body: { token } })).data,
    usePasswordLink: async (token, password) => (await sdk.usePasswordLink({ ...o, body: { token, password } })).data,

    grants: async (id) => (await sdk.listComponentGrants({ ...o, path: { id } })).data ?? [],
    setGrants: async (id, subjects) => (await sdk.setComponentGrants({ ...o, path: { id }, body: { subjects } })).data ?? [],

    quota: async (id) => (await sdk.workspaceQuota({ ...o, path: { id } })).data,
    setLimit: async (scope, id, key, value) => void (await sdk.setSetting({ ...o, path: { scope, key }, query: scope === "instance" ? undefined : { id }, body: { value } })),
    resetLimit: async (scope, id, key) => void (await sdk.resetSetting({ ...o, path: { scope, key }, query: scope === "instance" ? undefined : { id } })),

    ssoOptions: async () => (await sdk.ssoOptions(o)).data,
    providers: async () => (await sdk.listSsoProviders(o)).data ?? [],
    createProvider: async (body) => (await sdk.createSsoProvider({ ...o, body })).data,
    updateProvider: async (id, body) => (await sdk.updateSsoProvider({ ...o, path: { id }, body })).data,
    deleteProvider: async (id) => void (await sdk.deleteSsoProvider({ ...o, path: { id }, query: { confirm: true } })),
    testProvider: async (id) => (await sdk.testSsoProvider({ ...o, path: { id } })).data,
    discover: async (issuer) => (await sdk.discoverSsoIssuer({ ...o, body: { issuer } })).data,
    policy: async () => (await sdk.getSsoPolicy(o)).data,
    setPolicy: async (ssoOnly) => (await sdk.setSsoPolicy({ ...o, body: { ssoOnly, confirm: ssoOnly } })).data,
    identities: async () => (await sdk.listMyIdentities(o)).data ?? [],
    unlink: async (providerId) => void (await sdk.unlinkMyIdentity({ ...o, path: { providerId } })),
  };
}

// ---- pick the backend ----

let live: TeamApi | null = null;
let mock: Promise<TeamApi> | null = null;
let override: TeamApi | null = null;
const backend = (): Promise<TeamApi> =>
  override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= import("./mock").then((m) => m.mockTeam())) : Promise.resolve((live ??= createLive()));

/** Tests: replace the backend. */
export function setTeamApi(a: TeamApi | null) {
  override = a;
  mock = null;
}

/** The team API: every method waits for the backend (live or mock) and calls it. */
export const teamApi = new Proxy({} as TeamApi, {
  get: (_, k: keyof TeamApi) =>
    (...args: unknown[]) =>
      backend().then((b) => (b[k] as (...a: unknown[]) => unknown)(...args)),
}) as TeamApi;
