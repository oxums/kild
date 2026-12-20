// Which services the public status page lists: the shapes of
// GET/PUT /v1/status-page/services and the pure logic of the Choose services
// dialog (draft, counts, search, the body it saves). Rules live on the server
// (core/statuspage/selection.go); this mirrors them for the draft only.

export interface ChoiceService {
  id: string;
  name: string;
  /** The item's key on the public page (incidents list affected items by it). */
  key: string;
  kind: "service" | "database";
  shown: boolean;
  /** An admin picked it; false: new, following statuspage.page.new_services. */
  chosen: boolean;
}
export interface ChoiceEnv {
  id: string;
  name: string;
  projectId: string;
  projectName: string;
  production: boolean;
  shown: boolean;
  services: ChoiceService[];
}
/** One of Kild's own components, listed last under Platform. */
export interface ChoiceComponent {
  key: string;
  name: string;
  shown: boolean;
}
export interface Choices {
  /** Production first, then by project and environment name. */
  environments: ChoiceEnv[];
  components: ChoiceComponent[];
  /** statuspage.page.show_components: off hides the whole Platform group. */
  showComponents: boolean;
  newServices: boolean;
}
/** The dialog's edits: environment id → shown, envId/serviceId → shown, component key → shown. */
export interface Draft {
  envs: Record<string, boolean>;
  services: Record<string, boolean>;
  components: Record<string, boolean>;
}

export const svcKey = (envId: string, id: string) => `${envId}/${id}`;

export function draftOf(c: Choices): Draft {
  const d: Draft = { envs: {}, services: {}, components: Object.fromEntries(c.components.map((x) => [x.key, x.shown])) };
  for (const e of c.environments) {
    d.envs[e.id] = e.shown;
    for (const s of e.services) d.services[svcKey(e.id, s.id)] = s.shown;
  }
  return d;
}

/** Back to the defaults: production environments, every service and component on. */
export function defaultsOf(c: Choices): Draft {
  const d: Draft = { envs: {}, services: {}, components: Object.fromEntries(c.components.map((x) => [x.key, true])) };
  for (const e of c.environments) {
    d.envs[e.id] = e.production;
    for (const s of e.services) d.services[svcKey(e.id, s.id)] = true;
  }
  return d;
}

/**
 * The PUT body. Environments only where they differ from the production rule,
 * so a new production environment still appears; every listed service, so only
 * services added later count as new. Components only when hidden: a new one shows.
 */
export function payloadOf(c: Choices, d: Draft) {
  const environments: Record<string, boolean> = {};
  const services: Record<string, boolean> = {};
  for (const e of c.environments) {
    const shown = d.envs[e.id] ?? e.shown;
    if (shown !== e.production) environments[e.id] = shown;
    for (const s of e.services) services[svcKey(e.id, s.id)] = d.services[svcKey(e.id, s.id)] ?? s.shown;
  }
  const components: Record<string, boolean> = {};
  for (const x of c.components) if (!(d.components[x.key] ?? x.shown)) components[x.key] = false;
  return { environments, services, components };
}

/** Services the page lists (shown, in a shown environment) and environments with at least one. */
export function countShown(c: Choices, d: Draft) {
  let services = 0;
  let envs = 0;
  for (const e of c.environments) {
    if (!(d.envs[e.id] ?? e.shown)) continue;
    const n = e.services.filter((s) => d.services[svcKey(e.id, s.id)] ?? s.shown).length;
    services += n;
    if (n) envs++;
  }
  return { services, envs };
}

/** How many switches differ from what is saved. */
export function changeCount(c: Choices, d: Draft) {
  let n = 0;
  for (const e of c.environments) {
    if ((d.envs[e.id] ?? e.shown) !== e.shown) n++;
    for (const s of e.services) if ((d.services[svcKey(e.id, s.id)] ?? s.shown) !== s.shown) n++;
  }
  for (const x of c.components) if ((d.components[x.key] ?? x.shown) !== x.shown) n++;
  return n;
}

export interface ProjectGroup {
  id: string;
  name: string;
  envs: ChoiceEnv[];
}

/**
 * Environments by project, keeping the server's order (a project with a
 * production environment first). A query matches project, environment or
 * service names; a matching project or environment keeps all its services.
 */
export function groupByProject(envs: ChoiceEnv[], query: string): ProjectGroup[] {
  const q = query.trim().toLowerCase();
  const has = (s: string) => s.toLowerCase().includes(q);
  const out: ProjectGroup[] = [];
  const at = new Map<string, ProjectGroup>();
  for (const e of envs) {
    let env = e;
    if (q && !has(e.projectName) && !has(e.name)) {
      const services = e.services.filter((s) => has(s.name));
      if (!services.length) continue;
      env = { ...e, services };
    }
    let g = at.get(e.projectId);
    if (!g) {
      g = { id: e.projectId, name: e.projectName, envs: [] };
      at.set(e.projectId, g);
      out.push(g);
    }
    g.envs.push(env);
  }
  return out;
}
