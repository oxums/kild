// The in-browser registry logins (?mock=1), faithful to core/reglogin: nearest
// login wins, the registry is asked before a login is saved, tokens never come
// back. No registry is really asked, so the token decides the answer: one with
// "wrong", "scope" or "offline" in it is refused for that, an image with
// "missing" in its name does not exist. Images of acme, and any with "private"
// in the name, want a login. Connect GitHub says yes after a few seconds.
//
// localStorage["kild.mock.registries"] = "empty", "error", "many", "member" or
// "tokens" (no Connect GitHub), then a reload, shows those states.
import { ApiError } from "@/api/api";
import { mockServer } from "@/mock/index";
import type { Flow, Login, OldRegistryLogins, RegistriesApi, RegistryLoginIn, RegistryLoginPlace, RegistryLoginView, Result } from "./api";
import { dockerConfigHosts, hostOf, imageHost, loginName, presetOf } from "./logic";
import presets from "./presets.gen.json";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const mode = () => localStorage.getItem("kild.mock.registries") ?? "";
const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString();
const ok = (host: string, min: number): Result => ({ ok: true, code: "ok", title: `${host} takes this login`, message: "It works.", at: ago(min) });
const repoOf = (image: string) => (image.includes("/") && imageHost(image) !== "docker.io" ? image.slice(image.indexOf("/") + 1) : image).replace(/@.*$/, "").replace(/:[^/:]*$/, "");

const SEED: Login[] = [
  { id: "rlg_ecr", scope: "project", scopeId: "prj_example", host: "123456789012.dkr.ecr.eu-central-1.amazonaws.com", username: "AKIAEXAMPLE7KILD0000", hint: "…q8Zt", kind: "aws", createdAt: ago(9000), updatedAt: ago(9000), check: ok("123456789012.dkr.ecr.eu-central-1.amazonaws.com", 180) },
  { id: "rlg_ghcr", scope: "workspace", scopeId: "wsp_personal", host: "ghcr.io", path: "acme-archive", username: "grace-hopper", kind: "github", createdAt: ago(60_000), updatedAt: ago(20_000), ended: "GitHub no longer takes the sign-in: somebody revoked it" },
  { id: "rlg_hub", scope: "instance", host: "docker.io", username: "acmebot", hint: "dckr_pat_…x9Qk", kind: "token", createdAt: ago(40_000), updatedAt: ago(40_000), check: ok("docker.io", 35) },
  {
    id: "rlg_gitlab", scope: "instance", host: "registry.gitlab.com", path: "acme/platform", username: "deploy-kild", hint: "gldt-…77ab", kind: "token", createdAt: ago(90_000), updatedAt: ago(90_000),
    check: { ok: false, code: "wrong_token", title: "registry.gitlab.com refused this login", message: "The user name or the token is wrong, or the token has ended or was revoked. A personal, project or deploy token with read_registry.", at: ago(12) },
  },
];
const LONG = "registry.internal.acme-payments.example.com:5000";

let logins: Login[] | null = null;
let old: OldRegistryLogins[] | null = null;
const state = () =>
  (logins ??= mode() === "empty" ? [] : mode() === "many" ? [...SEED, ...Array.from({ length: 14 }, (_, i): Login => ({ ...SEED[2]!, id: `rlg_${i}`, host: LONG, path: `platform-engineering/team-${i + 1}/services`, username: "robot-account-for-continuous-delivery-of-payments" }))] : SEED.map((l) => ({ ...l })));

const fits = (l: Login, image: string) => l.host === imageHost(image) && (!l.path || `${repoOf(image)}/`.startsWith(`${l.path}/`));
const ORDER = { project: 0, workspace: 1, instance: 2 };
/** Nearest place first, then the longest path. */
const pick = (list: Login[], image: string) => list.filter((l) => fits(l, image)).sort((a, b) => ORDER[a.scope] - ORDER[b.scope] || (b.path ?? "").length - (a.path ?? "").length)[0];

/** The registry that wants a login for an image and has none that works. */
export const mockLoginHost = (image: string): string | undefined => {
  if (!/(^|\/)acme\/|private/.test(image)) return undefined;
  const l = pick(state(), image);
  return l && !l.ended && l.check?.ok !== false ? undefined : imageHost(image);
};

function verdict(host: string, token: string, image: string | undefined): Result {
  const at = new Date().toISOString();
  const need = presetOf(presets, host)!.need;
  if (token.includes("offline")) return { ok: false, code: "unreachable", at, title: `${host} could not be asked`, message: `Check the host's name, and that this server can reach it: curl -I https://${host}/v2/` };
  if (token.includes("wrong")) return { ok: false, code: "wrong_token", at, title: `${host} refused this login`, message: `The user name or the token is wrong, or the token has ended or was revoked. ${need}` };
  if (token.includes("scope")) return { ok: false, code: "missing_scope", at, title: "The token may not read packages", message: `The token itself is right, but it lacks a permission. ${need}` };
  if (image?.includes("missing")) return { ok: false, code: "image_not_found", at, image, title: `There is no image ${image}`, message: "The login works. Check the image's name and tag: the registry has none like that." };
  return { ...ok(host, 0), at, image, message: image ? `It can read ${image}.` : "It works." };
}
const hint = (t: string) => (t.length < 16 ? "…" : `${/^(github_pat_|gh[pous]_|glpat-|gldt-|hf_|dckr_[po]at_)/.exec(t)?.[0] ?? ""}…${t.slice(-4)}`);

/** What of an answer is about the login and not about one image. */
const kept = (r: Result, host: string): Result => (r.ok || r.code === "image_not_found" ? ok(host, 0) : r);

function server() {
  const s = mockServer();
  if (!s) throw new Error("The mock backend isn't running");
  return s;
}

function placesOf(at: { projectId?: string; workspaceId?: string }): RegistryLoginPlace[] {
  const s = server().state;
  const manage = mode() !== "member";
  const p = s.projects.find((x) => x.id === at.projectId);
  const w = p?.workspaceId ?? at.workspaceId;
  return [
    ...(p ? [{ scope: "project" as const, scopeId: p.id, name: p.name, manage }] : []),
    ...(w ? [{ scope: "workspace" as const, scopeId: w, name: "Personal", manage }] : []),
    { scope: "instance", name: "This Kild", manage },
  ];
}

function uses(l: Login, all: Login[]): RegistryLoginView["uses"] {
  const s = server();
  return s.state.environments.flatMap((e) => {
    const p = s.state.projects.find((x) => x.id === e.projectId)!;
    const mine = all.filter((x) => x.scope === "instance" || x.scopeId === p.id || x.scopeId === p.workspaceId);
    return s.draftResources(e.id).flatMap((r) => {
      const image = r.source?.repo || (r.kind !== "service" && r.kind !== "database") ? undefined : r.source?.image;
      return image && pick(mine, image)?.id === l.id ? [{ projectId: p.id, projectName: p.name, environmentId: e.id, environmentName: e.name, resourceId: r.id, name: r.name, image }] : [];
    });
  });
}

const refuse = (r: Result) => new ApiError(422, r.title, r.message, "registry_check_failed");
const find = (id: string) => {
  const l = state().find((x) => x.id === id);
  if (!l) throw new ApiError(404, "No such login", `There is no registry login ${id} any more. kild registry ls lists those there are.`, "not_found");
  return l;
};
const changed = (l: Pick<Login, "scope" | "scopeId">) => server().publish(["config", l.scope, l.scopeId].filter(Boolean).join("."), "registry.login.updated", "", { case: "json", value: new TextEncoder().encode("{}") }, false);

export function mockRegistries(): RegistriesApi {
  const flows = new Map<string, { flow: Flow; at: Pick<Login, "scope" | "scopeId">; path?: string; asked: number }>();
  const add = (l: Omit<Login, "id" | "createdAt" | "updatedAt">): Login => {
    if (state().some((x) => x.host === l.host && (x.path ?? "") === (l.path ?? "") && x.scope === l.scope && x.scopeId === l.scopeId))
      throw new ApiError(409, `There is a login for ${loginName(l as RegistryLoginView)} here already`, "Change that one, or limit one of the two to a path.", "login_exists");
    const at = new Date().toISOString();
    const made = { ...l, id: server().newId("rlg"), createdAt: at, updatedAt: at };
    state().push(made);
    changed(made);
    return made;
  };
  const ready = (b: RegistryLoginIn) => {
    const host = hostOf(b.host ?? "");
    const pre = presetOf(presets, host)!;
    if (!/^(localhost|[a-z0-9-]+(\.[a-z0-9-]+)+)(:\d+)?$/.test(host)) throw new ApiError(422, "Not a registry", `"${b.host ?? ""}" is no host name. Give the host as it stands in front of an image's name, like ghcr.io or registry.example.com:5000.`, "invalid_host");
    if (!b.token) throw new ApiError(422, "No token", `Paste a token for ${host}. ${pre.need}`, "invalid");
    if (host === "ghcr.io" && b.token.startsWith("github_pat_")) throw new ApiError(422, "GitHub's registry does not take this kind of token", `This is a fine-grained token. ${pre.need}`, "wrong_token_kind");
    if (!b.username) throw new ApiError(422, "No user name", `${host} wants a user name with the token. ${pre.userHint}`, "invalid");
    return host;
  };
  return {
    list: async (at, q) => {
      await sleep(180);
      if (mode() === "error") throw new ApiError(503, "Kild does not answer", "The server is restarting. Try again in a moment.", "unavailable");
      const places = placesOf(at);
      const here = state().filter((l) => places.some((p) => p.scope === l.scope && p.scopeId === l.scopeId));
      const items = here
        .toSorted((a, b) => ORDER[a.scope] - ORDER[b.scope] || a.host.localeCompare(b.host))
        .map((l) => ({ ...l, ...(mode() === "member" ? { username: undefined, hint: undefined } : {}), place: places.find((p) => p.scope === l.scope)!.name, uses: q?.uses ? uses(l, state()) : [] }));
      return {
        items, places, presets, github: mode() !== "tokens",
        appNote: mode() === "empty" ? undefined : "GitHub's registry does not take the sign-in of Kild's GitHub App. Kild tries again tomorrow; until then private images there need a login.",
        ...(q?.image ? { for: { image: q.image, host: imageHost(q.image), path: repoOf(q.image), loginId: pick(here, q.image)?.id } } : {}),
      };
    },
    add: async (b) => {
      await sleep(700);
      const at = { scope: b.scope ?? "instance", scopeId: b.scopeId || undefined };
      const hosts = dockerConfigHosts(b.token);
      if (hosts) {
        if (!hosts.length) throw new ApiError(422, "No logins in this Docker config", 'The file has no entry under "auths". Run docker login for the registry first, then paste ~/.docker/config.json again.', "invalid_docker_config");
        const has = (h: string) => state().some((l) => l.host === h && !l.path && l.scope === at.scope && l.scopeId === at.scopeId);
        const there = hosts.filter(has);
        return { imported: { kept: there, skipped: [], added: hosts.filter((h) => !has(h)).map((host) => add({ ...at, host, username: "from-docker-config", hint: "…", kind: "token", check: ok(host, 0) })) } };
      }
      const host = ready(b);
      const r = verdict(host, b.token, b.image);
      if (!r.ok && r.code !== "image_not_found" && !b.skipCheck) throw refuse(r);
      return { login: add({ ...at, host, path: b.path, username: b.username, hint: hint(b.token), kind: presetOf(presets, host)!.id === "aws" ? "aws" : "token", check: b.skipCheck ? undefined : kept(r, host) }) };
    },
    check: async (b) => {
      await sleep(700);
      return verdict(ready(b), b.token, b.image);
    },
    checkSaved: async (id, image) => {
      await sleep(600);
      const l = find(id);
      const r = l.check && !l.check.ok ? { ...l.check, at: new Date().toISOString() } : verdict(l.host, "", image);
      l.check = kept(r, l.host);
      changed(l);
      return r;
    },
    edit: async (id, b) => {
      await sleep(600);
      const l = find(id);
      if (b.token) {
        const r = verdict(l.host, b.token, b.image);
        if (!r.ok && r.code !== "image_not_found" && !b.skipCheck) throw refuse(r);
        Object.assign(l, { hint: hint(b.token), check: kept(r, l.host), updatedAt: r.at });
      }
      if (b.username !== undefined) l.username = b.username;
      if (b.path !== undefined) l.path = b.path || undefined;
      changed(l);
      return { ...l };
    },
    remove: async (id) => {
      await sleep(250);
      const l = find(id);
      logins = state().filter((x) => x.id !== id);
      changed(l);
    },
    connect: async (at, q) => {
      await sleep(500);
      const was = q.id ? find(q.id) : undefined;
      const path = (q.path || was?.path) || undefined;
      const there = state().find((l) => l.host === "ghcr.io" && l.path === path && l.scope === at.scope && l.scopeId === at.scopeId);
      if (there && there.kind !== "github") throw new ApiError(409, `There is a login for ${loginName(there as RegistryLoginView)} here already`, `Replace its token instead (it signs in as ${there.username}), or limit one of the two to a path, like ghcr.io/acme.`, "login_exists");
      const flow: Flow = { id: server().newId("ghc"), state: "waiting", userCode: "WDJB-MJHT", verificationUrl: "https://github.com/login/device", expiresAt: new Date(Date.now() + 900_000).toISOString(), intervalMs: 2000 };
      flows.set(flow.id, { flow, at: { scope: at.scope, scopeId: at.scopeId }, path, asked: 0 });
      return { ...flow };
    },
    flow: async (id) => {
      const f = flows.get(id);
      if (!f) throw new ApiError(404, "This sign-in is over", "Kild has restarted since, or the code ran out. Start again.", "not_found");
      if (++f.asked === 4) {
        logins = state().filter((l) => !(l.host === "ghcr.io" && l.path === f.path && l.scope === f.at.scope && l.scopeId === f.at.scopeId));
        const login = add({ ...f.at, host: "ghcr.io", path: f.path, username: "ada-lovelace", kind: "github", check: ok("ghcr.io", 0) });
        f.flow = { ...f.flow, state: "connected", message: "It works.", login };
      }
      return { ...f.flow };
    },
    old: async () => (old ??= mode() ? [] : [{ id: "agent:container", title: "container", hosts: ["quay.io"] }]),
    moveOld: async () => {
      await sleep(600);
      const added = (old ?? []).flatMap((o) => o.hosts).map((host) => add({ scope: "instance", host, username: "acme+kild", hint: "…", kind: "token" }));
      old = [];
      return { added, kept: [], left: [] };
    },
  };
}
