// KildApi against the Go server, over the OpenAPI-generated client
// (src/gen/api, regenerate with `bun run gen:api`). Cookie session
// (credentials: "include"), an Idempotency-Key on every POST, RFC 9457
// problems → ApiError. The generated types are mapped onto ./types.ts where
// they differ: nullable lists become [], string enums narrow to unions, and an
// empty draft (204) becomes null.
import { createClient, createConfig } from "@/gen/api/client";
import * as sdk from "@/gen/api/sdk.gen";
import type { CatalogKey as CatalogKeyView, ChangesetView, ComponentTransition as ComponentTransitionView, ComponentView, DeploymentView, Problem, ResourceView } from "@/gen/api/types.gen";
import type { ResolvedSetting, SettingDef } from "@/settings/types";
import { ApiError, type DomainAvailability, type KildApi } from "./api";
import { withAnsi } from "@/logs/ansi";
import { fromPullView } from "@/live/pull";

import type {
  PortTest,
  BackendChoices,
  CatalogKey,
  Changeset,
  ComponentApplyResult,
  ComponentInstance,
  ComponentTransition,
  Deployment,
  Environment,
  EnvironmentView,
  FileView,
  Icon,
  JsonSchema,
  Project,
  Resource,
  Session,
  SharedFileView,
  WireRef,
} from "./types";
import type { FixHint } from "@/fixes/logic";

// ---- server shapes → UI shapes ----

const toCatalogKey = (k: CatalogKeyView): CatalogKey => ({ ...k, kind: k.kind as CatalogKey["kind"] });

/** `schemas`: the view's configSchemas; the server sends a kind's schema once, not per resource (D87). */
export function toResource(r: ResourceView, schemas?: EnvironmentView["configSchemas"]): Resource {
  return {
    ...r,
    kind: r.kind as Resource["kind"],
    icon: r.icon as Icon,
    references: r.references ?? [],
    appliedDomains: (r.appliedDomains ?? undefined) as Resource["appliedDomains"],
    dependsOn: r.dependsOn ?? undefined,
    routeErrors: r.routeErrors ?? undefined,
    routePorts: (r.routePorts ?? undefined) as Resource["routePorts"],
    volumes: (r.volumes ?? []).map(({ volumeGroup, ...v }) => ({ ...v, ...(volumeGroup ? { sizeGroup: volumeGroup } : {}) })),
    // shortcut: cast until `bun run gen:api` has the file mount fields (D24).
    files: (r as { files?: FileView[] | null }).files ?? [],
    ...(r.volumeGroup ? { sizeGroup: r.volumeGroup } : {}),
    configSchema: schemas?.[r.kind as Resource["kind"]],
    status: r.status as Resource["status"],
  };
}

/** The draft, or null when there is none (204 → `{}`), it is empty, or it is no longer a draft. */
export function toChangeset(cs: ChangesetView | null | undefined): Changeset | null {
  if (!cs?.id || cs.state !== "draft" || !cs.changes?.length) return null;
  return { ...cs, state: "draft", changes: cs.changes };
}

const toDeployment = (d: DeploymentView): Deployment => ({ ...d, state: d.state as Deployment["state"] });

export function toComponent(c: ComponentView): ComponentInstance {
  return {
    ...c,
    state: c.state as ComponentInstance["state"],
    icon: c.icon?.kind ? (c.icon as Icon) : undefined,
    config: (c.config ?? {}) as Record<string, unknown>,
    configSchema: (c.configSchema ?? {}) as JsonSchema,
    tier: c.tier as ComponentInstance["tier"],
    // Negotiated contracts are what the instance can do: shown as capability chips.
    capabilities: c.contracts?.length ? Object.fromEntries(c.contracts.map((x) => [x.name, x.version])) : undefined,
  };
}

const toTransition = (t: ComponentTransitionView): ComponentTransition => ({
  ...t,
  from: t.from as ComponentTransition["from"],
  to: t.to as ComponentTransition["to"],
});

const toSession = (s: { user: Session["user"]; setupComplete: boolean; recoveryKeyPending?: boolean }): Session => ({
  user: s.user,
  setupComplete: s.setupComplete,
  recoveryKeyPending: s.recoveryKeyPending,
});

/** RFC 9457 problem (or whatever came back) → ApiError. Field errors (422) are folded into the detail. */
export function toApiError(err: unknown, res: Response | undefined): unknown {
  if (err instanceof ApiError) return err;
  if (!res) {
    if (err instanceof Error && err.name === "AbortError") return err;
    return new ApiError(0, "Can't reach the server", "Check your connection and try again.");
  }
  const p: Problem = typeof err === "object" && err !== null ? (err as Problem) : {};
  let detail = p.detail ?? (typeof err === "string" && err.trim() && err.length < 300 ? err.trim() : undefined);
  const fields = (p.errors ?? []).map((e) => e.message).filter((m) => m && !p.detail?.includes(m)); // a config error's detail already has them
  if (fields.length) detail = [detail, ...fields].filter(Boolean).join(" · ");
  const retry = p.retryAfterSeconds ?? (Number(res.headers.get("Retry-After")) || undefined);
  const e = new ApiError(p.status ?? res.status, p.title ?? (res.statusText || `Request failed (${res.status})`), detail, p.code, retry, (p as { hint?: FixHint }).hint ?? undefined);
  e.problem = p as Record<string, unknown>;
  return e;
}

// ---- the client ----

export function createHttpApi(base = ""): KildApi {
  const client = createClient(createConfig({ baseUrl: base, credentials: "include", throwOnError: true }));
  client.interceptors.request.use((req) => {
    req.headers.set("Accept", "application/json, application/problem+json");
    if (req.method === "POST" && !req.headers.has("Idempotency-Key")) req.headers.set("Idempotency-Key", crypto.randomUUID());
    return req;
  });
  client.interceptors.error.use((err, res) => toApiError(err, res));

  const o = { client, throwOnError: true } as const;
  const id = (v: string) => ({ ...o, path: { id: v } });

  return {
    // ---- auth ----
    async session() {
      try {
        return toSession((await sdk.getSession(o)).data);
      } catch (err) {
        if (err instanceof ApiError && err.status === 401) return null;
        throw err;
      }
    },
    async checkDomainDns(host, target) {
      const { data } = await sdk.checkDomainDns({ ...o, query: { host, target } });
      return { ready: data.ready, message: data.message, found: data.found ?? undefined };
    },
    async checkDomainAvailable(host, q = {}) {
      const { data } = await sdk.checkDomainAvailable({ ...o, query: { host, ...q } });
      return { ...data, code: data.code || undefined, wildcard: data.wildcard ?? undefined } as DomainAvailability;
    },
    testPort: async (rid, kind, port) => (await sdk.testResourcePort({ ...o, path: { id: rid, kind, port } })).data as PortTest,
    signIn: async (email, password) => toSession((await sdk.signIn({ ...o, body: { email, password } })).data),
    signOut: async () => void (await sdk.signOut(o)),
    setup: async (input) => toSession((await sdk.setup({ ...o, body: input })).data),
    setupStatus: async () => (await sdk.getSetup(o)).data,
    async checkSetupToken(token) {
      try {
        return (await sdk.checkSetupToken({ ...o, body: { token } })).data.valid;
      } catch (err) {
        // offline or a server error: unknown, the submit still verifies the token (429 is thrown: the screen shows when to retry)
        if (err instanceof ApiError && (err.status === 0 || err.status >= 500)) return null;
        throw err;
      }
    },
    users: async () => (await sdk.listUsers(o)).data.items ?? [],

    // ---- master key recovery ----
    setupRecoveryKey: async () => (await sdk.getSetupRecoveryKey(o)).data,
    confirmRecoveryKeySaved: async () => void (await sdk.confirmRecoveryKeySaved(o)),
    revealRecoveryKey: async (password) => (await sdk.revealRecoveryKey({ ...o, body: { password } })).data,
    rotateMasterKey: async (password) => (await sdk.rotateMasterKey({ ...o, body: { password, confirm: true } })).data,

    // ---- projects ----
    async projects() {
      const { data } = await sdk.listProjects({ ...o, query: { include: "environments" } });
      return { projects: (data.projects ?? []) as Project[], environments: (data.environments ?? []) as Environment[] };
    },
    async createProject(input) {
      const { data } = await sdk.createProject({ ...o, body: input });
      return { project: data.project as Project, environment: data.environment };
    },
    updateProject: async (pid, patch) => (await sdk.updateProject({ ...id(pid), body: patch })).data as Project,
    deleteProject: async (pid, confirmName) => void (await sdk.deleteProject({ ...id(pid), query: { confirm: confirmName } })),

    // ---- canvas ----
    async environmentView(envId) {
      const { data } = await sdk.getEnvironmentView(id(envId));
      const configSchemas = (data.configSchemas ?? {}) as EnvironmentView["configSchemas"];
      return {
        environment: data.environment,
        resources: (data.resources ?? []).map((r) => toResource(r, configSchemas)),
        configSchemas,
        wires: (data.wires ?? []).map((w) => ({ ...w, sources: (w.sources ?? []) as WireRef["sources"], refs: w.refs ?? undefined, lastSeen: w.lastSeen ?? undefined })),
        limits: data.limits,
        changeset: toChangeset(data.changeset),
        instantApply: data.instantApply,
        seq: data.seq,
        sizeGroups: (data.volumeGroups ?? []).map(({ members, ...g }) => ({ ...g, volumes: members ?? [] })),
        sharedFiles: (data as { sharedFiles?: SharedFileView[] | null }).sharedFiles ?? [],
      } satisfies EnvironmentView;
    },
    savePositions: async (envId, positions) => void (await sdk.savePositions({ ...id(envId), body: { positions } })),

    // ---- staged changes ----
    async stageCreate(input) {
      const { data } = await sdk.stageChange({ ...id(input.environmentId), body: { op: "create", input } });
      return toChangeset(data) ?? empty(input.environmentId);
    },
    async stageUpdate(envId, resourceId, patch) {
      const { data } = await sdk.stageChange({ ...id(envId), body: { op: "update", resourceId, patch } });
      return toChangeset(data) ?? empty(envId);
    },
    async stageDelete(envId, resourceId, opt) {
      const { data } = await sdk.stageChange({ ...id(envId), body: { op: "delete", resourceId, ...(opt?.removeDependencies && { removeDependencies: true }) } });
      return toChangeset(data) ?? empty(envId);
    },
    // shortcut: the server has no size-group endpoints yet (D48, the runtime agent's); swap these for sdk calls when they land.
    async stageGroup(envId, group) {
      const { data } = await sdk.stageChange({ ...id(envId), body: { op: "group", group } });
      return toChangeset(data) ?? empty(envId);
    },
    // shortcut: `as never` until `bun run gen:api` knows the change op "files" (D24).
    async stageSharedFiles(envId, files) {
      const { data } = await sdk.stageChange({ ...id(envId), body: { op: "files", files } as never });
      return toChangeset(data) ?? empty(envId);
    },
    discardChange: async (envId, changeId) => toChangeset((await sdk.discardChange({ ...o, path: { id: envId, changeId } })).data),
    discardAll: async (envId) => void (await sdk.discardChangeset(id(envId))),
    async applyChangeset(envId, input) {
      const { data } = await sdk.applyChangeset({ ...id(envId), body: input });
      return { revision: data.revision, deployments: (data.deployments ?? []).map(toDeployment) };
    },

    // ---- resources ----
    deployments: async (rid) => ((await sdk.listResourceDeployments(id(rid))).data ?? []).map(toDeployment),
    variables: async (rid) => (await sdk.resourceVariables(id(rid))).data ?? [],
    async variableCatalog(envId) {
      const { data } = await sdk.variableCatalog(id(envId));
      return {
        environmentId: data.environmentId,
        resources: (data.resources ?? []).map((r) => ({ ...r, icon: r.icon as Icon, keys: (r.keys ?? []).map(toCatalogKey) })),
        shared: (data.shared ?? []).map(toCatalogKey),
        functions: (data.functions ?? []).map((f) => ({ ...f, params: f.params ?? [] })),
      };
    },
    activity: async (pid, before, limit) => (await sdk.listProjectActivity({ ...o, path: { id: pid }, query: { before, limit } })).data ?? [],
    async detectBuildPlan(input) {
      const { data } = await sdk.detectBuildPlan({ ...o, body: input });
      const p = data.plan;
      return {
        matched: data.matched,
        builder: data.builder,
        notes: data.notes ?? [],
        attempts: data.attempts ?? [],
        plan: p && {
          builder: p.builder,
          language: p.language,
          languageVersion: p.language_version,
          framework: p.framework,
          dockerfilePath: p.dockerfile_path,
          install: p.install_command,
          build: p.build_command,
          start: p.start_command,
          ports: p.ports ?? [],
          steps: (p.steps ?? []).map((s) => ({ name: s.name ?? s.id ?? "", command: s.command })),
          warnings: p.warnings ?? [],
        },
      };
    },
    async deploymentSpec(depId) {
      const d = (await sdk.getDeployment(id(depId))).data.deployment;
      const { data } = await sdk.getDocument({ ...id(d.environmentId), query: { revision: d.revision } });
      const r = data.document?.resources?.[d.resourceId];
      if (!r) return null;
      const spec = (r.spec ?? {}) as { source?: Resource["source"]; config?: Record<string, unknown> };
      return {
        name: r.name,
        kind: r.kind,
        hostname: r.hostname,
        source: spec.source,
        config: spec.config,
        variables: Object.fromEntries(Object.entries(r.variables ?? {}).map(([k, v]) => [k, { value: v.value, sealed: !!v.sealed || !!v.secretRef }])),
        bindings: { ...data.document?.bindings, ...r.bindings },
      };
    },
    async deploymentPull(depId) {
      const p = (await sdk.getDeployment(id(depId))).data.pull;
      return p ? fromPullView(p) : null;
    },
    redeploy: async (rid) => toDeployment((await sdk.redeployResource(id(rid))).data),
    uploadSource: async (rid, archive, message) =>
      toDeployment(
        (
          await sdk.uploadSource({
            ...id(rid),
            body: archive as never,
            bodySerializer: null,
            headers: { "Content-Type": "application/gzip", ...(message ? { "X-Kild-Message": message } : {}) },
          })
        ).data as DeploymentView,
      ),
    restart: async (rid) => void (await sdk.restartResource(id(rid))),
    rollback: async (depId) => toDeployment((await sdk.rollbackDeployment(id(depId))).data),
    abort: async (depId) => void (await sdk.abortDeployment(id(depId))),
    async metrics(rid, range) {
      const { data } = await sdk.resourceMetrics({ ...id(rid), query: { range: range as never } });
      const calls = data as { invocations?: number[] | null; invocationErrors?: number[] | null; requests?: number[] | null; requestErrors?: number[] | null; previewRequests?: number[] | null; previewRequestErrors?: number[] | null }; // functions and static sites only
      return { t: data.t ?? [], cpu: data.cpu ?? [], mem: data.mem ?? [], rx: data.rx ?? [], tx: data.tx ?? [], invocations: calls.invocations ?? undefined, invocationErrors: calls.invocationErrors ?? undefined, requests: calls.requests ?? undefined, requestErrors: calls.requestErrors ?? undefined, previewRequests: calls.previewRequests ?? undefined, previewRequestErrors: calls.previewRequestErrors ?? undefined };
    },
    async logs(rid, q) {
      const { data } = await sdk.resourceLogs({
        ...id(rid),
        query: { ...q, levels: q.levels?.length ? q.levels : undefined, since: q.since?.toString(), until: q.until?.toString() },
      });
      return (data ?? []).map((l) => withAnsi({ seq: l.seq ?? 0, timeMs: l.time_ms ?? 0, stream: l.stream ?? "", text: l.text ?? "", deploymentId: l.deployment_id ?? "", traceId: l.trace_id || undefined, spanId: l.span_id || undefined, marker: l.marker || undefined }));
    },
    // Raw bytes (Content-Disposition attachment), so plain fetch rather than the JSON client.
    async fileContent(rid, fid, q) {
      const qs = new URLSearchParams({ rendered: String(!!q?.rendered), head: String(!!q?.head) });
      let res: Response;
      try {
        res = await fetch(`${base}/v1/resources/${encodeURIComponent(rid)}/files/${encodeURIComponent(fid)}/content?${qs}`, { credentials: "include" });
      } catch (err) {
        throw toApiError(err, undefined);
      }
      if (!res.ok) throw toApiError(await res.json().catch(() => res.statusText), res);
      return res.blob();
    },
    shareProviders: async () => (await sdk.logShareProviders(o)).data ?? [],
    shareLogs: async (rid, body) => (await sdk.shareResourceLogs({ ...id(rid), body })).data,

    async backends(rid) {
      const d = (await sdk.listResourceBackends(id(rid))).data;
      return {
        ...d,
        default: { ...d.default, from: (d.default.from || undefined) as BackendChoices["default"]["from"] },
        options: (d.options ?? []).map((x) => ({ ...x, provides: x.provides ?? [], warnings: x.warnings ?? [] })),
      };
    },

    // ---- components ----
    components: async () => ((await sdk.listComponents(o)).data ?? []).map(toComponent),
    async component(cid) {
      const { data } = await sdk.getComponent(id(cid));
      return { instance: toComponent(data.instance), transitions: (data.transitions ?? []).map(toTransition) };
    },
    configureComponent: async (cid, config, confirm) =>
      toComponent((await sdk.configureComponent({ ...id(cid), body: { config }, ...(confirm && { query: { confirm } }) })).data),
    testComponent: async (cid, config) => (await sdk.testComponent({ ...id(cid), body: { config } })).data,
    setComponentEnabled: async (cid, enabled, opts) =>
      toComponent(
        (
          await sdk.controlComponent({
            ...o,
            path: { id: cid, action: enabled ? "enable" : "disable" },
            query: opts?.newDefault ? { newDefault: opts.newDefault } : undefined,
          })
        ).data.instance,
      ),
    async componentUsage(cid) {
      const { data } = await sdk.componentUsage(id(cid));
      return { count: data.count, resources: data.resources ?? [] };
    },
    controlComponent: async (cid, action) =>
      toComponent(
        action === "crash"
          ? (await sdk.crashComponent({ ...o, path: { id: cid }, query: { confirm: true } })).data.instance
          : (await sdk.controlComponent({ ...o, path: { id: cid, action } })).data.instance,
      ),
    componentCatalog: async () =>
      ((await sdk.listComponentCatalog(o)).data ?? []).flatMap((e) =>
        e.info
          ? [
              {
                component: e.definition.id,
                displayName: e.info.displayName,
                description: e.info.description,
                icon: e.info.icon,
                docsUrl: e.info.docsUrl,
                schema: (e.info.instanceSchema ?? {}) as JsonSchema,
                defaults: (e.info.defaults ?? {}) as Record<string, unknown>,
                requirements: e.requirements,
                unavailable: e.unavailable,
              },
            ]
          : [],
      ),
    createComponent: async (body) => toComponent((await sdk.createComponent({ ...o, body })).data),
    setDefaultComponent: async (cid) => toComponent((await sdk.setDefaultComponent(id(cid))).data.instance),
    renameComponent: async (cid, name) => toComponent((await sdk.renameComponent({ ...id(cid), body: { name } })).data.instance),
    setComponentIcon: async (cid, icon) => toComponent((await sdk.renameComponent({ ...id(cid), body: { icon: icon ?? {} } })).data.instance),
    deleteComponent: async (cid, confirmName) => void (await sdk.deleteComponent({ ...id(cid), query: { confirm: confirmName } })),
    addMissingComponents: async () => ((await sdk.addMissingComponents(o)).data ?? []).map((r) => ({ ...r, status: r.status as ComponentApplyResult["status"] })),

    // ---- settings ----
    async settings(opts = {}) {
      const { all, ...chain } = opts;
      const { data } = await sdk.listSettings({ ...o, query: { client: !all, ...chain } });
      return { defs: (data.defs ?? []) as SettingDef[], values: (data.values ?? []) as ResolvedSetting[] };
    },
    setSetting: async (key, value, ref = { scope: "user" }, confirm) =>
      (await sdk.setSetting({ ...o, path: { scope: ref.scope, key }, query: ref.id ? { id: ref.id } : undefined, body: { value, confirm: confirm || undefined } })).data as ResolvedSetting,
    resetSetting: async (key, ref = { scope: "user" }, confirm) => (await sdk.resetSetting({ ...o, path: { scope: ref.scope, key }, query: { id: ref.id || undefined, confirm: confirm || undefined } })).data as ResolvedSetting,
  };
}

/** What a stage call returns when the edit emptied the draft (the server answers 204). */
const empty = (environmentId: string): Changeset => ({ id: "", environmentId, baseRevision: 0, state: "draft", changes: [] });
