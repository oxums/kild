// The in-browser token and federation backend (?mock=1), faithful to
// core/tokens and core/api/ops_tokens.go closely enough for the UI to exercise
// every branch: lifetimes capped per type, deploy tokens limited to read and
// deploy, rotation with a grace window, typed confirmation on rule deletes,
// the "pins a repository" rule for GitHub, and the trust test.
//
// Try: rotate a revoked token (409 token_revoked); add a GitHub rule with
// subject repo:* and no repository claim (refused); test with a JWT whose
// signature part is "invalid" and Verify on (signature fails).
// `kild link` (/cli/authorize?code=…): any code is a pending request from
// "LAPTOP-7"; approving links it a few seconds later. BBBB-BBBB is unknown
// (404), ZZZZ-ZZZZ has expired, GGGG-GGGG comes from a different network.
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { CLIENTS, isTokenOf } from "@/mcp/clients";
import { getSetting } from "@/settings/store";
import type { TokensApi } from "@/tokens/api";
import { evaluate, GITHUB_ISSUER, pinsProblem, parsePaste } from "@/tokens/logic";
import type { CreateTokenInput, DeviceRequest, ScopeInfo, Token, TokenLimits, Trust, TrustCheck, TrustInput } from "@/tokens/types";
import { mockServer } from "./index";
import type { MockServer } from "./server";

interface State {
  tokens: Token[];
  trusts: Trust[];
}

/** Pending `kild link` requests by code (memory only, like the server's 10 minute codes). */
const devices = new Map<string, DeviceRequest & { approvedAt?: number; grant?: { name: string; scopes: string[]; lifetimeSeconds: number } }>();
/** How long the mock CLI takes to poll after an approval. */
const LINK_AFTER = 3500;
/** How long after its token was made the mock agent connects with it. */
const AGENT_AFTER = 8000;

const MIN = 60_000;
const H = 60 * MIN;
const D = 24 * H;
const iso = (t: number) => new Date(t).toISOString();
const clone = <T>(v: T): T => (v === undefined ? v : (JSON.parse(JSON.stringify(v)) as T));
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const B62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
const rand = (n: number) => Array.from(crypto.getRandomValues(new Uint8Array(n)), (b) => B62[b % 62]).join("");
const fail = (status: number, what: string, why: string, fix: string, code?: string) => new ApiError(status, what, `${why}; ${fix}`, code);

export const LIMITS: TokenLimits = {
  maxLifetimeSeconds: { pat: 365 * 86400, prj: 90 * 86400, dep: 90 * 86400, fed: 3600 },
  federatedTtlSeconds: 900,
  graceSeconds: 3600,
  maxGraceSeconds: 7 * 86400,
  warnDays: 7,
  defaultAudience: "kild",
  maxPerUser: 100,
};

/** core/tokens Scopes(). */
export const SCOPES: ScopeInfo[] = [
  { scope: "*", title: "Everything", description: "Everything the owner may do (same as no scopes)." },
  { scope: "read", title: "Read", description: "See projects, environments, services, logs and metrics." },
  { scope: "deploy", title: "Deploy", description: "Deploy, redeploy, restart and roll back." },
  { scope: "edit", title: "Edit", description: "Stage and apply changes: services, variables, settings." },
  { scope: "stage", title: "Stage only", description: "Stage changes in the owner's draft for review; never apply them (what the assistant and AI agents get)." },
  { scope: "create", title: "Create", description: "Add projects and environments." },
  { scope: "manage", title: "Manage", description: "Members, protection and deletion. Never applies to project, deploy or federated tokens." },
  { scope: "environment:read", title: "Read environments", description: "Read, limited to environments." },
  { scope: "environment:deploy", title: "Deploy environments", description: "Deploy, limited to environments." },
  { scope: "environment:edit", title: "Edit environments", description: "Edit, limited to environments." },
  { scope: "project:read", title: "Read projects", description: "Read, limited to projects." },
];
const KNOWN = new Set(SCOPES.map((s) => s.scope));

export function newSecret(type: string): string {
  return `kild_${type}_${rand(32)}_${rand(6)}`;
}
const hintOf = (secret: string) => `…${secret.slice(-4)}`;
const id = (p: string) => `${p}_${rand(12).toLowerCase()}`;

function seed(server: MockServer): State {
  const now = Date.now();
  const uid = server.state.user.id;
  const env = (eid: string) => server.state.environments.find((e) => e.id === eid);
  const prod = env("env_prod")?.id ?? server.state.environments[0]?.id;
  const staging = env("env_staging")?.id ?? prod;
  const pid = server.state.projects[0]?.id ?? "prj_example";
  const side = server.state.projects[1]?.id ?? pid;
  const t = (o: Partial<Token> & Pick<Token, "type" | "name">, created: number, life: number): Token => ({
    id: id("tok"),
    userId: uid,
    hint: hintOf(newSecret(o.type)),
    createdAt: iso(now - created),
    expiresAt: iso(now - created + life),
    ...o,
  });
  const trust: Trust = {
    id: id("trust"),
    projectId: pid,
    name: "acme/shop · main",
    provider: "github",
    issuer: GITHUB_ISSUER,
    audience: LIMITS.defaultAudience,
    subject: "repo:*:ref:refs/heads/main",
    claims: { repository: "acme/shop", repository_owner_id: "1234567" },
    environmentId: prod,
    scopes: ["deploy", "read"],
    ttlSeconds: 900,
    ownerId: uid,
    createdAt: iso(now - 20 * D),
    updatedAt: iso(now - 20 * D),
    lastUsedAt: iso(now - 40 * MIN),
    lastSubject: "repo:acme/shop:ref:refs/heads/main",
    lastIp: "140.82.112.4",
    uses: 37,
  };
  const fed = (ago: number, sub = "repo:acme/shop:ref:refs/heads/main"): Token =>
    t({ type: "fed", name: `GitHub Actions run ${Math.round(1000 + Math.random() * 9000)}`, projectId: pid, environmentId: prod, scopes: ["deploy", "read"], trustId: trust.id, subject: sub, lastUsedAt: iso(now - ago + MIN), lastUsedIp: "140.82.112.4" }, ago, 15 * MIN);
  const tokens: Token[] = [
    t({ type: "pat", name: "laptop CLI", lastUsedAt: iso(now - 2 * H), lastUsedIp: "203.0.113.24" }, 40 * D, 365 * D),
    t({ type: "prj", name: "GitHub Actions · staging", environmentId: staging, scopes: ["deploy", "read"], lastUsedAt: iso(now - 5 * H), lastUsedIp: "140.82.112.9" }, 12 * D, 90 * D),
    t({ type: "prj", name: "side-quest CI", projectId: side }, 3 * D, 30 * D),
    t({ type: "dep", name: "deploy bot", environmentId: prod, scopes: ["deploy", "read"], lastUsedAt: iso(now - 20 * MIN), lastUsedIp: "198.51.100.7" }, 30 * D - 10 * H, 30 * D),
    t({ type: "pat", name: "metrics script", scopes: ["read"], lastUsedAt: iso(now - 3 * D), lastUsedIp: "203.0.113.24" }, 27 * D, 30 * D),
    t({ type: "pat", name: "old laptop", revokedAt: iso(now - 4 * D) }, 60 * D, 365 * D),
    t({ type: "dep", name: "preview deployer", environmentId: staging, scopes: ["deploy"] }, 40 * D, 30 * D),
    t({ type: "pat", name: "kild CLI on LAPTOP-7", source: "cli", device: { client: "kild CLI", hostname: "LAPTOP-7", os: "windows", arch: "amd64", version: "0.4.2", ip: "203.0.113.24" }, lastUsedAt: iso(now - 12 * MIN), lastUsedIp: "203.0.113.24" }, 9 * D, 90 * D),
    t({ type: "pat", name: "kild CLI on ada-mbp", source: "cli", scopes: ["deploy", "read"], device: { client: "kild CLI", hostname: "ada-mbp", os: "darwin", arch: "arm64", version: "0.4.1", ip: "198.51.100.31" }, lastUsedAt: iso(now - 2 * D), lastUsedIp: "198.51.100.31" }, 50 * D, 90 * D),
    t({ type: "pat", name: "kild CLI on build-box", source: "cli", scopes: ["read"], device: { client: "kild CLI", hostname: "build-box", os: "linux", arch: "arm64", version: "0.4.2", ip: "10.0.4.12" } }, 1 * D, 7 * D),
    fed(40 * MIN),
    fed(3 * H),
    fed(26 * H),
  ];
  tokens.sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt));
  return { tokens, trusts: [trust] };
}

let instance: TokensApi | null = null;

export function mockTokens(): TokensApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockTokens(server));
}

/** For tests. */
export function resetMockTokens() {
  instance = null;
}

export function createMockTokens(server: MockServer, limits: TokenLimits = LIMITS): TokensApi {
  const holder = server.state as typeof server.state & { tokens?: State };
  const st = (): State => (holder.tokens ??= seed(server));
  const save = () => server.persist();

  async function call<T>(fn: () => T): Promise<T> {
    const lo = getSetting("ui.mock.latency_min");
    const hi = getSetting("ui.mock.latency_max");
    await sleep(lo + Math.random() * Math.max(0, hi - lo));
    if (!server.state.signedIn) throw new ApiError(401, "Not signed in", "Your session has ended. Sign in again.", "unauthorized");
    return clone(fn());
  }

  const uid = () => server.state.user.id;
  const envOf = (eid: string) => server.state.environments.find((e) => e.id === eid);
  const projectOf = (pid: string) => {
    const p = server.state.projects.find((x) => x.id === pid);
    if (!p) throw fail(404, "Project not found", `No project with id ${pid}`, "it may have been deleted; reload the page", "not_found");
    return p;
  };
  const visible = (t: Token, now: number) => !(t.revokedAt && now - Date.parse(t.revokedAt) > 30 * D) && now - Date.parse(t.expiresAt) < 30 * D;
  const mine = (tid: string) => {
    const t = st().tokens.find((x) => x.id === tid && x.userId === uid());
    if (!t) throw fail(404, "Token not found", `You have no token with id ${tid}`, "it may have been removed after 30 days; reload the list", "not_found");
    return t;
  };

  const normScopes = (list: string[] | undefined): string[] => {
    const out = new Set<string>();
    for (const raw of list ?? []) {
      const s = raw.trim().toLowerCase();
      if (!s) continue;
      if (!KNOWN.has(s) && !/^(instance|workspace|project|environment|component|user):(\*|read|create|edit|stage|deploy|manage)$/.test(s))
        throw fail(422, "Unknown scope", `“${raw}” isn't a scope`, "use read, deploy, edit, create, manage or <kind>:<action> (GET /v1/token-options lists them)", "invalid");
      out.add(s);
    }
    return out.has("*") ? [] : [...out].sort();
  };

  const trustOf = (pid: string, tid: string) => {
    const t = st().trusts.find((x) => x.id === tid && x.projectId === pid);
    if (!t) throw fail(404, "Trust rule not found", `No trust rule ${tid} in this project`, "it may have been deleted in another tab; reload the page", "not_found");
    return t;
  };

  function apply(t: Trust, input: TrustInput) {
    const bad = (why: string, fix: string) => fail(422, "Invalid trust rule", why, fix, "invalid");
    const name = input.name.trim();
    if (!name) throw bad("a trust rule needs a name", "name it e.g. “GitHub deploys from main”");
    if (st().trusts.some((o) => o.id !== t.id && o.projectId === t.projectId && o.name.toLowerCase() === name.toLowerCase()))
      throw fail(409, "Name taken", `this project already has a trust rule named “${name}”`, "pick another name", "conflict");
    const issuer = input.issuer.trim();
    if (!/^https:\/\/[^\s?#]+$/.test(issuer)) throw bad(`issuer: “${issuer}” isn't an https URL without query or fragment`, `for GitHub Actions use ${GITHUB_ISSUER}`);
    const subject = input.subject.trim();
    if (!subject) throw bad("subject: the pattern is empty", "use * to match anything");
    const claims: Record<string, string> = {};
    for (const [k0, v0] of Object.entries(input.claims ?? {})) {
      const k = k0.trim();
      if (!k) throw bad("a claim condition has no claim name", "remove the empty row");
      if (["iss", "aud", "sub"].includes(k)) throw bad(`claim “${k}” has its own field`, "set it there instead");
      if (["exp", "nbf", "iat", "jti"].includes(k)) throw bad(`claim “${k}” is checked by Kild already`, "remove the condition");
      claims[k] = v0.trim();
    }
    const pin = pinsProblem(issuer, subject, claims);
    if (pin) throw bad(pin.replace(/\.$/, ""), "pin a repository (GitHub) or fixed text");
    const ttl = input.ttlSeconds || limits.federatedTtlSeconds;
    const max = limits.maxLifetimeSeconds.fed ?? 3600;
    if (ttl < 60 || ttl > max) throw bad(`token lifetime must be between 60 seconds and ${max / 60} minutes (tokens.federated.max_ttl); got ${ttl}s`, "pick a preset");
    if (input.environmentId) {
      const e = envOf(input.environmentId);
      if (!e || e.projectId !== t.projectId) throw bad(`environment ${input.environmentId} belongs to another project`, "pick one of this project's environments");
    }
    Object.assign(t, {
      name,
      provider: input.provider ?? "",
      issuer,
      audience: input.audience?.trim() || limits.defaultAudience,
      subject,
      claims: Object.keys(claims).length ? claims : undefined,
      environmentId: input.environmentId || undefined,
      scopes: normScopes(input.scopes).filter((s) => s !== "manage"),
      ttlSeconds: ttl,
      disabled: !!input.disabled,
      ownerId: uid(),
      updatedAt: iso(Date.now()),
    });
  }

  /** An agent uses its token for the first time (token.used on the user's topic). */
  function connect(tid: string) {
    const t = st().tokens.find((x) => x.id === tid);
    if (!t || t.revokedAt) return;
    Object.assign(t, { lastUsedAt: iso(Date.now()), lastUsedIp: "203.0.113.24" });
    save();
    server.publish("user", "token.used", tid, { case: "json", value: jsonBytes({ lastUsedAt: t.lastUsedAt, lastUsedIp: t.lastUsedIp }) });
  }

  const strip = (d: DeviceRequest & { approvedAt?: number; grant?: unknown }): DeviceRequest => {
    const { approvedAt: _a, grant: _g, ...rest } = d;
    return rest;
  };

  /** The request behind a code, created on first look; an approved one links once the "CLI" has polled. */
  function device(raw: string): DeviceRequest {
    const letters = raw.toUpperCase().replace(/[^A-Z0-9]/g, "");
    const peer = /^\d{12}$/.test(letters); // another Kild asks for its Instances page (D377)
    const code = `${letters.slice(0, letters.length / 2)}-${letters.slice(letters.length / 2)}`;
    if (!(peer || /^[A-Z]{8}$/.test(letters)) || letters === "BBBBBBBB")
      throw fail(404, "No sign-in with this code", `no \`kild link\` is waiting for the code ${code}: it may be mistyped or already cleaned up`, "check the code in your terminal, or run `kild link` again", "not_found");
    const now = Date.now();
    let d = devices.get(code);
    if (!d) {
      d = {
        userCode: code,
        state: letters === "ZZZZZZZZ" ? "expired" : "pending",
        clientName: "kild CLI",
        hostname: "LAPTOP-7",
        os: "windows",
        arch: "amd64",
        version: "0.4.2",
        address: letters === "GGGGGGGG" ? "185.220.101.4" : "203.0.113.24",
        network: letters === "GGGGGGGG" ? "different_network" : "same_address",
        scopes: [],
        lifetimeSeconds: 90 * 86400,
        maxLifetimeSeconds: limits.maxLifetimeSeconds.pat ?? 365 * 86400,
        tokenName: "kild CLI on LAPTOP-7",
        createdAt: iso(now - 20_000),
        expiresAt: iso(letters === "ZZZZZZZZ" ? now - MIN : now + 10 * MIN - 20_000),
        ...(peer && { peerOrigin: "https://home.kild.example", peerAddress: letters.startsWith("4") ? "https://shop.kild.example" : location.origin, clientName: "Kild", hostname: "Home", os: "linux", tokenName: "Instances page of home.kild.example", scopes: ["instance:read", "project:read"], network: "different_network" as const }),
      };
      devices.set(code, d);
    }
    if (d.state === "pending" && Date.parse(d.expiresAt) <= now) d.state = "expired";
    if (d.state === "approved" && d.grant && now - (d.approvedAt ?? now) > LINK_AFTER) {
      const secret = newSecret("pat");
      const token: Token = {
        id: id("tok"),
        type: "pat",
        name: d.grant.name,
        userId: uid(),
        scopes: d.grant.scopes,
        hint: hintOf(secret),
        createdAt: iso(now),
        expiresAt: iso(now + d.grant.lifetimeSeconds * 1000),
        source: d.peerOrigin ? "peer" : "cli",
        device: { client: d.clientName, hostname: d.hostname, os: d.os, arch: d.arch, version: d.version, ip: d.address },
      };
      st().tokens.unshift(token);
      save();
      Object.assign(d, { state: "linked", tokenId: token.id });
    }
    return strip(d);
  }

  function create(input: CreateTokenInput, now: number): { token: Token; secret: string } {
    const bad = (why: string, fix: string) => fail(422, "Can't create this token", why, fix, "invalid");
    const name = input.name.trim();
    if (!name) throw bad("the token needs a name", "name it after where it's used, e.g. “laptop CLI”");
    if (!["pat", "prj", "dep"].includes(input.type)) throw bad(`type ${input.type} can't be created here`, "use pat, prj or dep");
    let scopes = normScopes(input.scopes);
    let environmentId: string | undefined;
    let projectId: string | undefined;
    if (input.type === "prj" || input.type === "dep") {
      if (input.environmentId) {
        const e = envOf(input.environmentId);
        if (!e) throw fail(404, "Environment not found", `no environment ${input.environmentId}`, "pick another", "not_found");
        environmentId = e.id;
        projectId = e.projectId;
      } else if (input.type === "prj" && input.projectId) {
        projectId = projectOf(input.projectId).id;
      } else {
        throw bad(input.type === "dep" ? "deploy tokens need an environment" : "project tokens need an environment or a project", "pick where the token may act");
      }
      if (scopes.includes("manage")) throw bad("project and deploy tokens can't manage", "remove the manage scope");
      if (input.type === "dep") {
        if (!scopes.length) scopes = ["deploy", "read"];
        const extra = scopes.filter((s) => !["read", "deploy", "environment:read", "environment:deploy"].includes(s));
        if (extra.length) throw bad(`deploy tokens may only read and deploy (got ${extra.join(", ")})`, "use a project token for more");
      }
    }
    const exp = Date.parse(input.expiresAt);
    if (!Number.isFinite(exp) || exp <= now) throw bad("expiresAt must be in the future", "pick a later date");
    const max = (limits.maxLifetimeSeconds[input.type] ?? 0) * 1000;
    if (max && exp - now > max + MIN) throw bad(`${input.type} tokens live at most ${Math.round(max / D)} days`, "pick an earlier expiry");
    const live = st().tokens.filter((t) => t.userId === uid() && !t.revokedAt && Date.parse(t.expiresAt) > now && t.type !== "fed").length;
    if (live >= limits.maxPerUser) throw fail(409, "Too many tokens", `you have ${live} active tokens, the most allowed (tokens.max_per_user)`, "revoke unused ones first", "conflict");
    const secret = newSecret(input.type);
    const token: Token = { id: id("tok"), type: input.type, name, userId: uid(), environmentId, projectId, scopes, hint: hintOf(secret), createdAt: iso(now), expiresAt: iso(exp) };
    st().tokens.unshift(token);
    return { token, secret };
  }

  return {
    list: () =>
      call(() => {
        const now = Date.now();
        return st()
          .tokens.filter((t) => t.userId === uid() && visible(t, now))
          .sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt));
      }),
    create: (input) =>
      call(() => {
        const r = create(input, Date.now());
        save();
        if (CLIENTS.some((c) => isTokenOf(c, r.token.name))) setTimeout(() => connect(r.token.id), AGENT_AFTER);
        return r;
      }),
    rotate: (tid, graceSeconds) =>
      call(() => {
        const now = Date.now();
        const t = mine(tid);
        if (t.revokedAt) throw fail(409, "Token revoked", `“${t.name}” was revoked ${new Date(t.revokedAt).toLocaleDateString()}`, "create a new token instead", "token_revoked");
        if (Date.parse(t.expiresAt) <= now) throw fail(409, "Token expired", `“${t.name}” has already expired`, "create a new token instead", "token_expired");
        if (t.type === "fed" || t.type === "oauth") throw fail(422, "Can't rotate this token", `${t.type === "fed" ? "federated" : "app"} tokens are short-lived and renewed by their issuer`, "nothing to do: CI gets a new one every run", "invalid");
        const grace = (graceSeconds ?? limits.graceSeconds) * 1000;
        if (grace < 0 || grace > limits.maxGraceSeconds * 1000) throw fail(422, "Grace too long", `the grace may be at most ${limits.maxGraceSeconds / 3600} hours (tokens.rotate.max_grace)`, "pick a shorter one", "invalid");
        const life = Date.parse(t.expiresAt) - Date.parse(t.createdAt);
        const secret = newSecret(t.type);
        const token: Token = { ...t, id: id("tok"), hint: hintOf(secret), createdAt: iso(now), expiresAt: iso(now + life), lastUsedAt: undefined, lastUsedIp: undefined };
        if (grace === 0) t.revokedAt = iso(now);
        else t.expiresAt = iso(Math.min(Date.parse(t.expiresAt), now + grace));
        st().tokens.unshift(token);
        save();
        return { token, secret, previous: t };
      }),
    revoke: (tid) =>
      call(() => {
        const t = mine(tid);
        t.revokedAt ??= iso(Date.now());
        save();
        return undefined;
      }),
    rename: (tid, name) =>
      call(() => {
        const t = mine(tid);
        const n = name.trim();
        if (!n || n.length > 200) throw fail(422, "Invalid name", n ? "a token name may be at most 200 characters" : "a token needs a name", "pick a shorter name", "invalid");
        t.name = n;
        save();
        return t;
      }),
    options: () => call(() => ({ limits, scopes: SCOPES })),

    deviceRequest: (code) => call(() => device(code)),
    approveDevice: (code, input) =>
      call(() => {
        const d = device(code);
        if (d.state !== "pending") throw fail(409, `This request was already ${d.state}`, `the code ${d.userCode} is no longer waiting for approval`, "run `kild link` again in your terminal for a new code", "conflict");
        const life = input.lifetimeSeconds ?? d.lifetimeSeconds;
        if (life <= 0 || life > d.maxLifetimeSeconds) throw fail(422, "Lifetime too long", `CLI tokens live at most ${Math.round(d.maxLifetimeSeconds / 86400)} days (auth.token.max_lifetime)`, "pick a shorter lifetime", "invalid");
        Object.assign(d, { state: "approved", approvedAt: Date.now(), approvedBy: uid(), grant: { name: input.name?.trim() || d.tokenName, scopes: normScopes(input.scopes ?? d.scopes), lifetimeSeconds: life } });
        return strip(d);
      }),
    denyDevice: (code) =>
      call(() => {
        const d = device(code);
        if (d.state !== "pending") throw fail(409, `This request was already ${d.state}`, `the code ${d.userCode} is no longer waiting for approval`, "run `kild link` again in your terminal for a new code", "conflict");
        d.state = "denied";
        return strip(d);
      }),

    trusts: (pid) =>
      call(() => {
        projectOf(pid);
        return st().trusts.filter((t) => t.projectId === pid);
      }),
    trust: (pid, tid) => call(() => trustOf(pid, tid)),
    createTrust: (pid, input) =>
      call(() => {
        projectOf(pid);
        if (st().trusts.filter((t) => t.projectId === pid).length >= 50)
          throw fail(422, "Too many trust rules", "this project has 50 trust rules, the most allowed (tokens.federation.max_rules)", "delete unused ones first", "invalid");
        const now = iso(Date.now());
        const t: Trust = { id: id("trust"), projectId: pid, name: "", issuer: "", audience: "", subject: "", ttlSeconds: 0, ownerId: uid(), createdAt: now, updatedAt: now, uses: 0 };
        apply(t, input);
        st().trusts.push(t);
        save();
        return t;
      }),
    updateTrust: (pid, tid, input) =>
      call(() => {
        const t = trustOf(pid, tid);
        const draft = clone(t);
        apply(draft, input);
        Object.assign(t, draft);
        if (!draft.claims) delete t.claims;
        save();
        return t;
      }),
    deleteTrust: (pid, tid, confirm) =>
      call(() => {
        const t = trustOf(pid, tid);
        if (confirm !== t.name)
          throw new ApiError(428, "Confirmation required", `Deleting trust rule “${t.name}” (CI using it stops deploying). Send ?confirm=${t.name} (the rule's name).`, "confirmation_required");
        st().trusts = st().trusts.filter((x) => x.id !== tid);
        save();
        return undefined;
      }),
    testTrust: (pid, input) =>
      call(() => {
        projectOf(pid);
        let rule: Pick<Trust, "issuer" | "audience" | "subject" | "claims" | "disabled">;
        if (input.trustId) rule = trustOf(pid, input.trustId);
        else if (input.rule) rule = { ...input.rule, audience: input.rule.audience?.trim() || limits.defaultAudience, claims: input.rule.claims ?? null };
        else throw fail(422, "Nothing to test", "pass a saved rule (trustId) or the unsaved form (rule)", "fill in the rule first", "invalid");
        let claims: Record<string, unknown>;
        const checks: TrustCheck[] = [];
        if (input.token) {
          const p = parsePaste(input.token);
          if (p.kind !== "jwt") throw fail(422, "Not a JWT", "the token isn't three base64url parts with a JSON payload", "paste the whole token, or its claims as JSON", "invalid");
          claims = p.claims;
          if (input.verify) {
            const sig = input.token.trim().split(".")[2] ?? "";
            const ok = sig !== "" && sig !== "invalid";
            checks.push({ condition: "signature", expected: `signed by ${rule.issuer}`, actual: ok ? "valid" : "invalid", pass: ok, detail: ok ? undefined : "the signature doesn't verify against the issuer's published keys" });
            const exp = Number(claims.exp);
            const live = Number.isFinite(exp) && exp * 1000 > Date.now();
            checks.push({ condition: "expiry", expected: "not expired", actual: Number.isFinite(exp) ? new Date(exp * 1000).toISOString() : "no exp", pass: live, detail: live ? undefined : "GitHub tokens live 5 minutes; test with a fresh one" });
          }
        } else if (input.claims) claims = input.claims;
        else throw fail(422, "Nothing to test", "pass a JWT (token) or its claims (claims)", "paste one into the box", "invalid");
        const r = evaluate({ issuer: rule.issuer, audience: rule.audience, subject: rule.subject, claims: rule.claims ?? undefined }, { iss: "", aud: "", ...claims });
        checks.push(...r.checks);
        if (rule.disabled) checks.push({ condition: "disabled", expected: "enabled", actual: "disabled", pass: false, detail: "the rule is turned off" });
        return { match: checks.every((c) => c.pass), checks, claims, subject: String(claims.sub ?? "") };
      }),
  };
}
