// THE REST SEAM. Every REST call the UI makes goes through `KildApi`.
// `http.ts` implements it against the Go server with the OpenAPI-generated
// client (src/gen/api); `mock/api.ts` implements it in the browser.
import type { FixHint } from "@/fixes/logic";
import type { LogEntry } from "@/live/logs";
import type { TestResult } from "@/forms/SchemaForm";
import type { ResolvedSetting, SettingDef, SettingScope } from "@/settings/types";
import type {
  PortTest,
  ActivityItem,
  BackendChoices,
  Changeset,
  ComponentApplyResult,
  ComponentCatalogItem,
  ComponentInstance,
  ComponentTransition,
  Deployment,
  Environment,
  EnvironmentView,
  Dependency,
  FileMountInput,
  ID,
  Icon,
  ImagePull,
  Project,
  RecoveryKey,
  Resource,
  Session,
  SharedFileInput,
  User,
  Variable,
  VariableCatalog,
} from "./types";

export interface NewServiceInput {
  environmentId: ID;
  name: string;
  kind: Resource["kind"];
  /** DNS label; derived from the name when empty. */
  hostname?: string;
  icon: Icon;
  source?: Resource["source"];
  /** Default: the kind's schema defaults. */
  config?: Record<string, unknown>;
  position: { x: number; y: number };
}

export interface ResourcePatch {
  name?: string;
  /** DNS label; empty derives it from the name again. */
  hostname?: string;
  icon?: Icon;
  config?: Record<string, unknown>;
  /** Replaces the source: a repository (with its branch) or an image. */
  source?: { repo?: string; branch?: string; image?: string };
  /** Variable edits: value null removes the variable. */
  variables?: Record<string, string | null>;
  /** Replaces the attached volumes, in mount order ([] detaches all). */
  volumes?: { volume: ID; mountPath: string }[];
  /** Volumes: a size group id to join, or "" to leave (keeps config.sizeBytes if given, else the group's max). */
  volumeGroup?: ID;
  /** Write-only variable edits: encrypted at rest, never returned (null removes one). */
  sealedVariables?: Record<string, string | null>;
  /** Replaces the environment's shared variables attached to this resource, by key. */
  sharedVariables?: string[];  /** Replaces the mounted files, in tab order ([] unmounts all). At most limits.service.files; paths unique per service. */
  files?: FileMountInput[];
  /** Replaces the services it starts after ([] clears them); the server refuses cycles. */
  dependsOn?: Dependency[];
  /** Binding edits, aspect → component instance id; null returns it to the default. Only `backend` (D136). */
  bindings?: Record<string, string | null>;
}

export interface LogQuery {
  q?: string;
  regex?: boolean;
  case?: boolean;
  levels?: string[];
  /** ms since the epoch */
  since?: number;
  until?: number;
  deploymentId?: string;
  beforeSeq?: number;
  limit?: number;
}

/** What a deployment ran: its resource as of the deployment's revision, for the deployment diff. */
export interface DeploymentSpec {
  name: string;
  kind: string;
  hostname?: string;
  source?: Resource["source"];
  config?: Record<string, unknown>;
  /** name → value; sealed ones carry no value. */
  variables: Record<string, { value?: string; sealed: boolean }>;
  /** Component kind → instance id the resource was bound to (the components used). */
  bindings: Record<string, string>;
}

export interface ShareProvider {
  id: string;
  name: string;
  enabled: boolean;
  reason?: string;
  expiry: string;
  maxBytes: number;
}

export interface ShareResult {
  url?: string;
  provider: string;
  lines: number;
  bytes: number;
  redactions: number;
  expiry: string;
  truncated?: boolean;
}

/** What a builder would do with a repository (POST /v1/build/detect), shown before the first build. */
export interface BuildPlan {
  builder?: string;
  language?: string;
  languageVersion?: string;
  framework?: string;
  dockerfilePath?: string;
  install?: string;
  build?: string;
  start?: string;
  ports: number[];
  steps: { name: string; command?: string }[];
  warnings: string[];
}
export interface BuildPlanResult {
  /** False: no builder fits; `attempts` and `notes` say why. */
  matched: boolean;
  builder?: string;
  plan?: BuildPlan;
  notes: string[];
  attempts: { builder: string; matched: boolean; error?: string }[];
}

export interface DnsCheck {
  ready: boolean;
  message?: string;
  found?: string[];
}

/** GET /v1/domains/available (D153): whether a host can be given to a service, and which publisher's wildcard already covers it. */
export interface DomainAvailability {
  host: string;
  available: boolean;
  code?: "invalid" | "taken";
  message?: string;
  /** The publisher whose wildcard answers host (one label under its base): no DNS record needed. */
  wildcard?: { via: string; kind: "router" | "cf" | "ts"; name: string; base: string };
  /** Why a host under a publisher's base is still not covered (the apex, or two levels deep). */
  note?: string;
}

export interface KildApi {
  // auth
  session(): Promise<Session | null>;
  signIn(email: string, password: string): Promise<Session>;
  signOut(): Promise<void>;
  /** First run: exchange the one-time setup token for the owner account. */
  setup(input: { token: string; name: string; email: string; password: string }): Promise<Session>;
  setupStatus(): Promise<{ setupComplete: boolean; codeLength?: number }>;
  /**
   * Checks a setup token without redeeming it. null: the server can't check tokens (the UI just doesn't show a verdict).
   * Too many checks from one address: throws ApiError 429 (code rate_limited, `retryAfter` seconds).
   */
  checkSetupToken(token: string): Promise<boolean | null>;
  /** Whether a custom domain points at `target` (the service's generated domain); message says which record to create. */
  checkDomainDns(host: string, target: string): Promise<DnsCheck>;
  /** Whether host is free in the whole instance (other services, environments, your draft, sandbox ports, Kild's own names); resourceId's own domains don't count. */
  checkDomainAvailable(host: string, o?: { environmentId?: ID; resourceId?: ID }): Promise<DomainAvailability>;
  /** Syncs the routes, then connects to a public TCP/UDP port and the replicas behind it (D98). */
  testPort(resourceId: ID, kind: "tcp" | "udp", port: number): Promise<PortTest>;
  /** Everyone on the instance (admins only; others get 403). */
  users(): Promise<User[]>;

  // master key recovery (owner only)
  /** During setup, until confirmed saved (then 409 recovery_key_saved). */
  setupRecoveryKey(): Promise<RecoveryKey>;
  /** Ends the setup step: the owner saved the recovery key. */
  confirmRecoveryKeySaved(): Promise<void>;
  /** Download again later; needs the password (403 wrong_password). Audited. */
  revealRecoveryKey(password: string): Promise<RecoveryKey>;
  /** New master key, data keys rewrapped; returns the new recovery key (the old one stops working). */
  rotateMasterKey(password: string): Promise<RecoveryKey & { oldKeyId: string; rewrapped: number }>;

  // projects and environments (one call returns both, no waterfall)
  projects(): Promise<{ projects: Project[]; environments: Environment[] }>;
  createProject(input: { name: string; icon?: Icon }): Promise<{ project: Project; environment: Environment }>;
  /** Renames or restyles a project (not staged: projects have no draft). */
  updateProject(id: ID, patch: { name?: string; icon?: Icon }): Promise<Project>;
  /** Deletes the project, its environments and its data key (crypto-shred). `confirmName` must equal the project name. */
  deleteProject(id: ID, confirmName: string): Promise<void>;

  // canvas: one request for the whole environment
  environmentView(environmentId: ID): Promise<EnvironmentView>;
  /** Positions are not staged (dragging never creates a revision). */
  savePositions(environmentId: ID, positions: Record<ID, { x: number; y: number }>): Promise<void>;

  // staged changes: every edit lands in the draft changeset
  stageCreate(input: NewServiceInput): Promise<Changeset>;
  stageUpdate(environmentId: ID, resourceId: ID, patch: ResourcePatch): Promise<Changeset>;
  /**
   * Stage a delete. When others wait for it (dependsOn) the server answers 409 has_dependents;
   * `removeDependencies` drops the dependency from them in the same draft.
   */
  stageDelete(environmentId: ID, resourceId: ID, o?: { removeDependencies?: boolean }): Promise<Changeset>;
  /**
   * Size groups (D48), staged like any change: no id creates one; `delete` with `confirm`
   * removes one that still has volumes (each keeps the group's max as its own size).
   * A volume joins or leaves with `ResourcePatch.volumeGroup`.
   */
  stageGroup(environmentId: ID, change: { id?: ID; name?: string; maxBytes?: number; delete?: boolean; confirm?: boolean }): Promise<Changeset>;
  /** Shared files (D24), staged: null removes one and unmounts it from every service in the same draft. */
  stageSharedFiles(environmentId: ID, files: Record<string, SharedFileInput | null>): Promise<Changeset>;
  discardChange(environmentId: ID, changeId: ID): Promise<Changeset | null>;
  discardAll(environmentId: ID): Promise<void>;
  /**
   * Apply the draft and deploy what changed. A draft that deletes resources
   * needs `confirmDestructive` (otherwise 428 with code "confirmation_required").
   */
  applyChangeset(
    environmentId: ID,
    /** `resources`: only the changes of these, the rest stays in the draft. */
    input: { message?: string; deploy: boolean; confirmDestructive?: boolean; resources?: ID[] },
  ): Promise<{ revision: number; deployments: Deployment[] }>;

  // resources
  deployments(resourceId: ID): Promise<Deployment[]>;
  variables(resourceId: ID): Promise<Variable[]>;
  /** Everything a variable value in the environment can reference (autocomplete, previews, cycle checks). */
  variableCatalog(environmentId: ID): Promise<VariableCatalog>;
  /** The resource as the deployment ran it (null: nothing kept for it, e.g. a demo deployment from before a reload). */
  deploymentSpec(deploymentId: ID): Promise<DeploymentSpec | null>;
  /** A deployment's image pull while it starts (and a while after); null when none is tracked. Live updates: `deployment.pull` on env.<id>. */
  deploymentPull(deploymentId: ID): Promise<ImagePull | null>;
  /** A project's activity, newest first; `before` (an item's seq) pages back. */
  activity(projectId: ID, before?: number, limit?: number): Promise<ActivityItem[]>;
  /** Clones the repository and asks the builders which fits; nothing is built or staged. */
  detectBuildPlan(input: { projectId: ID; repo: string; branch?: string; /** Monorepos: the folder to detect in. */ rootDirectory?: string }): Promise<BuildPlanResult>;
  /** noCache: built without what is in the build cache. `on`: this one build on a machine of your choice, whatever the build list says (D495). */
  redeploy(resourceId: ID, noCache?: boolean, on?: { buildOn?: string; clearCache?: boolean; confirm?: boolean }): Promise<Deployment>;
  /** Deploys a source archive (.tar.gz, as `kild up`); the resource must be applied, and a g/upload component must run. */
  uploadSource(resourceId: ID, archive: Blob, message?: string): Promise<Deployment>;
  restart(resourceId: ID): Promise<void>;
  rollback(deploymentId: ID): Promise<Deployment>;
  abort(deploymentId: ID): Promise<void>;
  /** Series for the Metrics tab: [timesMs, cpu, memBytes, rxBps, txBps]. */
  /** invocations / invocationErrors: functions only, runs per step. requests: functions' HTTP invocations, static sites' requests (with requestErrors, the 5xx ones), per step. previewRequests / previewRequestErrors: static sites' deployment previews, apart (D310). */
  metrics(resourceId: ID, range: string): Promise<{ t: number[]; cpu: number[]; mem: number[]; /** Missing: none in the range. */ swap?: number[]; /** How busy its GPUs were, 0 to 100, and the memory used of them. Missing: it had none. */ gpu?: number[]; gpuMemory?: number[]; rx: number[]; tx: number[]; invocations?: number[]; invocationErrors?: number[]; requests?: number[]; requestErrors?: number[]; previewRequests?: number[]; previewRequestErrors?: number[] }>;
  /** Kept log lines, oldest first, filtered on the server (older lines for scrolling back: beforeSeq). */
  logs(resourceId: ID, query: LogQuery): Promise<LogEntry[]>;
  /**
   * A mounted file's bytes (GET /v1/resources/{id}/files/{file}/content): as stored, or `rendered` with ${{ }} filled
   * as a deployment would get them now (secrets masked). Your draft unless `head`. Sealed content needs edit permission.
   */
  fileContent(resourceId: ID, fileId: ID, o?: { rendered?: boolean; head?: boolean }): Promise<Blob>;
  /** Paste services logs can be uploaded to, in menu order. */
  shareProviders(): Promise<ShareProvider[]>;
  /** Uploads log text to a paste service through the server (dryRun: only counts what would be sent). */
  shareLogs(resourceId: ID, input: { provider: string; text: string; title?: string; redact: boolean; dryRun?: boolean }): Promise<ShareResult>;

  /** The container backends a resource can run on, each usable or not with the reason (D136). Not admin-only. */
  backends(resourceId: ID): Promise<BackendChoices>;

  // components (admin)
  components(): Promise<ComponentInstance[]>;
  component(id: ID): Promise<{ instance: ComponentInstance; transitions: ComponentTransition[] }>;
  /** `confirm`: go ahead with a change the server asked to confirm (428 confirmation_required, e.g. n/cf DNS-free dropping names). */
  configureComponent(id: ID, config: Record<string, unknown>, confirm?: boolean): Promise<ComponentInstance>;
  testComponent(id: ID, config: Record<string, unknown>): Promise<TestResult>;
  /**
   * Enable (start and keep running) or disable (stop and keep stopped). Disabling the default of a kind
   * needs `newDefault` when the kind has other instances (409 default_needs_replacement), and is refused
   * when it is the only instance and resources use it (409 component_in_use).
   */
  setComponentEnabled(id: ID, enabled: boolean, opts?: { newDefault?: ID }): Promise<ComponentInstance>;
  /** Resources that bind this instance or inherit it as the default of its kind. */
  componentUsage(id: ID): Promise<{ count: number; resources: { id: ID; name: string; environmentId: ID; inherited: boolean }[] }>;
  /** Restart (resets the crash backoff) or crash on purpose (kills the process to test recovery; confirmed by the caller). */
  controlComponent(id: ID, action: "restart" | "crash"): Promise<ComponentInstance>;
  /** Components that can be added, with their settings schema and defaults. */
  componentCatalog(): Promise<ComponentCatalogItem[]>;
  /** Creates and starts an instance; isDefault makes it the default of its kind. */
  createComponent(input: { component: string; name?: string; config?: Record<string, unknown>; isDefault?: boolean; icon?: Icon }): Promise<ComponentInstance>;
  /** Creates every component this build ships that works with its defaults and doesn't exist yet (idempotent; D76). */
  addMissingComponents(): Promise<ComponentApplyResult[]>;
  /** Makes it the default instance of its kind. */
  setDefaultComponent(id: ID): Promise<ComponentInstance>;
  renameComponent(id: ID, name: string): Promise<ComponentInstance>;
  /** null goes back to the catalog's icon. */
  setComponentIcon(id: ID, icon: Icon | null): Promise<ComponentInstance>;
  /** Drains, stops and deletes it; confirmName is its exact name (the server's ?confirm=). */
  deleteComponent(id: ID, confirmName: string): Promise<void>;

  // settings (core/config over REST)
  /** all: server settings too (admins; others get the dashboard's). The ids add those scopes' overrides to the chain. */
  settings(opts?: { all?: boolean; workspaceId?: string; projectId?: string; environmentId?: string }): Promise<{ defs: SettingDef[]; values: ResolvedSetting[] }>;
  /** At ref (default: you). confirm: the user confirmed a dangerous setting. */
  setSetting(key: string, value: unknown, ref?: { scope: SettingScope; id?: string }, confirm?: boolean): Promise<ResolvedSetting>;
  resetSetting(key: string, ref?: { scope: SettingScope; id?: string }, confirm?: boolean): Promise<ResolvedSetting>;
}

/** Thrown by KildApi implementations; carries an RFC 9457 problem. */
export class ApiError extends Error {
  readonly status: number;
  readonly detail?: string;
  /** Stable machine-readable code, e.g. not_found, confirmation_required, hostname_taken. */
  readonly code?: string;
  /** Seconds until a rate-limited request may be retried (429: problem retryAfterSeconds or Retry-After). */
  readonly retryAfter?: number;
  /** A known failure (D146, problem `hint`): what it is, why, and the steps that fix it. */
  readonly hint?: FixHint;
  /** The whole problem document, for codes that carry more (invalid_query: diagnostics). */
  problem?: Record<string, unknown>;
  constructor(status: number, title: string, detail?: string, code?: string, retryAfter?: number, hint?: FixHint) {
    super(title);
    this.status = status;
    this.detail = detail;
    this.code = code;
    this.retryAfter = retryAfter;
    this.hint = hint;
  }
  /** The place in the guide that explains it, when the server names one. */
  get docs(): string | undefined {
    const d = this.problem?.docs;
    return typeof d === "string" && /^https?:\/\//i.test(d) ? d : undefined;
  }
}

/** Whether sending again can help: the network, a timeout, a busy or failing server. */
export function retryable(e: unknown): boolean {
  if (!(e instanceof ApiError)) return !(e instanceof DOMException && e.name === "AbortError");
  return e.status === 0 || e.status === 408 || e.status === 429 || e.status >= 500;
}

let impl: KildApi | null = null;

/** Called once at boot by src/app/boot.ts with the http or mock implementation. */
export function setApi(a: KildApi) {
  impl = a;
}

/** The active API. Import this, never http.ts or mock/api.ts directly. */
export const api: KildApi = new Proxy({} as KildApi, {
  get(_t, prop: keyof KildApi) {
    if (!impl) throw new Error("api used before boot");
    const v = impl[prop];
    return typeof v === "function" ? v.bind(impl) : v;
  },
});
