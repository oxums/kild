// Domain types as the web app sees them. JSON names follow core/api's views
// (gen/openapi/kild.json); api/http.ts maps the generated types onto these
// where they differ (nullable lists, string enums narrowed to unions).
import type { BuiltOn, DocumentDiff, PortSwitch } from "@/gen/api/types.gen";

export type ID = string;
export type ISODate = string;

export interface Icon {
  kind: "emoji" | "lucide" | "svgl" | "upload";
  value: string;
  /** "#rrggbb": tints a Lucide glyph and is the service's brand colour (wire ends) for any kind. Absent: the icon's own colour. */
  color?: string;
}

export interface User {
  id: ID;
  email: string;
  name: string;
  avatarUrl?: string;
  role: "owner" | "admin" | "user";
}

/** Who did what in a project (GET /v1/projects/{id}/activity; live as "activity" on project.<id>). */
export interface ActivityItem {
  seq: number;
  /** changes.applied, deploy.started, deploy.succeeded, deploy.failed, deploy.crashed, deploy.cancelled, deploy.restarted, deploy.paused, deploy.resumed, deploy.removed, cron.ran */
  kind: string;
  /** One readable sentence, e.g. "Deployed web-app (revision 4)". */
  text: string;
  time: ISODate;
  /** A user id, or "system". */
  actorId?: string;
  environmentId?: ID;
  resourceId?: ID;
  deploymentId?: ID;
  revision?: number;
  message?: string;
}

export interface Session {
  user: User;
  /** Instance setup is done; when false the UI shows the setup-token screen. */
  setupComplete: boolean;
  /** Owner only: the master key's recovery copy is not confirmed saved yet; the app shows that step before anything else. */
  recoveryKeyPending?: boolean;
  /** false: they came in with another provider and have no password here yet. */
  hasPassword?: boolean;
  /** Without a password: how long this session can set one. Later they sign in again first. */
  firstPasswordUntil?: string;
  /** Only single sign-on counts for them here: a password would open nothing. */
  passwordOff?: boolean;
  /** This session came through the main instance (peers/signin). */
  throughMain?: boolean;
  /** And it enters the password for this instance before it makes something that outlives it. */
  mustConfirm?: boolean;
}

/** The master key as a recovery code (core/api RecoveryKeyView). */
export interface RecoveryKey {
  /** 13 groups of 4 base32 characters. */
  code: string;
  keyId: string;
  /** Suggested download name. */
  fileName: string;
  /** The downloadable .txt: the code with instructions. */
  text: string;
  at: ISODate;
}

/** Who made something, readable by every project member. */
export interface Author {
  id: ID;
  name: string;
  initials: string;
  /** "#rrggbb", stable per user. */
  color: string;
  avatarUrl?: string;
}

export interface Project {
  id: ID;
  workspaceId: ID;
  name: string;
  description?: string;
  icon: Icon;
  createdAt: ISODate;
}

export interface Environment {
  id: ID;
  projectId: ID;
  name: string;
  protected: boolean;
  headRevision: number;
  createdAt?: string;
}

export type DeploymentState =
  | "queued"
  | "waiting"
  | "building"
  | "deploying"
  | "active"
  | "sleeping"
  /** Stopped by hand (Pause); only Resume starts it, a request never does. */
  | "paused"
  | "draining"
  | "removed"
  | "failed"
  | "crashed"
  | "skipped"
  | "cancelled";

export interface Deployment {
  id: ID;
  environmentId: ID;
  resourceId: ID;
  revision: number;
  state: DeploymentState;
  step?: string;
  attempt: number;
  message?: string;
  imageDigest?: string;
  triggeredBy?: string;
  /** The name of the user who started it, as it was then. */
  triggeredByName?: string;
  rollbackOf?: string;
  createdAt: ISODate;
  updatedAt: ISODate;
  finishedAt?: ISODate;
  // UI proposal (not yet in core/domain): source metadata and placement.
  title: string; // commit or PR title
  commitSha?: string;
  repoUrl?: string;
  node?: string; // "server-1"
  /** The machine a failed or crashed one failed on: "server" for this server's own, else a node's id. Without it `node` is only this server's name. */
  nodeId?: string;
  /** The container component instance that runs it ("agent:container" when the agent hosts it). */
  containerBackend?: string;
  /** The CPU architecture it was built for and runs on (amd64, arm64, riscv64); unset on older deployments. */
  architecture?: string;
  /** It runs under emulation (QEMU): not the server's architecture, several times slower (D91). */
  emulated?: boolean;
  buildStartedAt?: ISODate;
  buildFinishedAt?: ISODate;
  /** Which machine builds or built its image, and while none does what it waits for (D412). Unset while only the server builds. */
  builtOn?: BuiltOn;
}

export type PullPhase = "resolving" | "downloading" | "extracting" | "done" | "failed";
export type PullLayerStatus = "waiting" | "downloading" | "verifying" | "downloaded" | "extracting" | "done" | "exists";

/** A starting deployment's image pull (D83): GET /v1/deployments/{id} `pull`, live `deployment.pull` on env.<id>. */
export interface ImagePull {
  deploymentId: ID;
  resourceId: ID;
  image: string;
  phase: PullPhase;
  /** Downloaded, over the layers not already on the server. */
  doneBytes: number;
  /** Sum of the known layer sizes; a lower bound while layersUnknown > 0. */
  totalBytes: number;
  /** Smart layer transfer: of totalBytes, what came from the registry of the base image and not from another machine. */
  savedBytes?: number;
  /** That registry: "docker.io". */
  savedFrom?: string;
  layersUnknown: number;
  /** Smoothed download speed; 0 outside "downloading". */
  bytesPerSec: number;
  /** Download time left; -1 while unknown. */
  etaMs: number;
  layers: { id: string; status: PullLayerStatus; current: number; total: number; from?: string }[];
  /** The image was already on the server. */
  cached: boolean;
  /** Set when the image is no download but is sent there: "the server" from the machine that built it (image is empty then), or the machine it runs on. */
  to?: string;
  startedAtMs: number;
  finishedAtMs?: number;
  /** Phase failed: what happened, why, and the fix. */
  error?: string;
  reason?: "auth" | "not_found" | "platform" | "rate_limit" | "no_space" | "stalled" | "network" | "tls" | "other";
}

export type ResourceKind = "service" | "function" | "database" | "bucket" | "volume" | "sandbox" | "cron" | "static" | "queue" | "kv" | "vm";

/**
 * Where a volume's usedBytes comes from: measured by the volume driver, notDeployed (no data on
 * disk until its service's first deployment), or unknown (being measured). Absent: an older server (measured).
 */
export type VolumeUsageState = "measured" | "notDeployed" | "unknown";

/** A volume attached to a service (D46): one footer tab per volume, in mount order. */
export interface Volume {
  id: ID;
  name: string;
  usedBytes: number;
  usage?: VolumeUsageState;
  /** 0 when it is in a size group: the group's max is its limit. */
  sizeBytes: number;
  mountPath: string;
  /** Its size group (D48), if any. */
  sizeGroup?: ID;
}

/** Where a mounted file's content comes from (D24). */
export type FileSource = "text" | "upload" | "variable" | "shared";

/** A single file mounted into a service (D24, core/api FileView): one footer tab each, after the volumes. */
export interface FileView {
  id: ID;
  /** Absolute path inside the service. */
  path: string;
  /** The path's last element. */
  name: string;
  source: FileSource;
  /** source variable: the variable whose value is the content. */
  variable?: string;
  /** source shared: the shared file's name. */
  shared?: string;
  /** ${{ }} references are filled at deploy. */
  template: boolean;
  /** Secret: encrypted at rest, never returned in the view. */
  sealed: boolean;
  /** Uploaded bytes (base64 on the wire), never templated. */
  binary: boolean;
  /** Octal, e.g. "0444". */
  mode: string;
  /** Stored size; 0 for a variable (unknown until deploy) or a secret. */
  sizeBytes: number;
  /** Only from live events and this tab's own edits: the view comes without (D455). */
  content?: string;
  /** Which text it is, for a text file that is not sealed: sha256:<hex>. */
  digest?: string;
  /** P2b live reload: what a content change does (default redeploy); signal and command rewrite the file in place. */
  onChange?: "redeploy" | "signal" | "command";
  /** onChange signal: e.g. SIGHUP; empty: deploy.files.reload_signal. */
  reloadSignal?: string;
  /** onChange command: run in the service with sh -c. */
  reloadCommand?: string;
}

/** A file of the environment that several services mount, each at its own path. */
export interface SharedFileView {
  name: string;
  template: boolean;
  sealed: boolean;
  binary: boolean;
  sizeBytes: number;
  content?: string;
  digest?: string;
  /** Resource ids that mount it, sorted. */
  mountedBy: ID[];
}

/** One file of a service in ResourcePatch.files: id keeps or edits an existing one; exactly one source. */
export interface FileMountInput {
  id?: ID;
  path: string;
  /** Text, or base64 with encoding "base64". Omit to keep the existing content. */
  content?: string;
  encoding?: "" | "base64";
  sealed?: boolean;
  variable?: string;
  shared?: string;
  template?: boolean;
  mode?: string;
  /** P2b live reload: what a content change does (default redeploy); signal and command rewrite the file in place. */
  onChange?: "redeploy" | "signal" | "command";
  /** onChange signal: e.g. SIGHUP; empty: deploy.files.reload_signal. */
  reloadSignal?: string;
  /** onChange command: run in the service with sh -c. */
  reloadCommand?: string;
}

/** Creates or edits a shared file (null in the map deletes it and unmounts it everywhere). */
export interface SharedFileInput {
  content?: string;
  encoding?: "" | "base64";
  sealed?: boolean;
  template?: boolean;
}

/** A size group (D48): a named quota its volumes share; a member has no size of its own. */
export interface SizeGroup {
  id: ID;
  name: string;
  maxBytes: number;
  /** What its volumes use together. */
  usedBytes: number;
  /** Its volumes (the draft included). */
  volumes: ID[];
  /** True: usedBytes and enforced come from the volume driver; false: usedBytes is an estimate. */
  measured?: boolean;
  /** The driver blocks writes at maxBytes. */
  enforced?: boolean;
  /** Why the max isn't enforced, and how to turn enforcement on. */
  enforcementDetail?: string;
}

/** A resource on the canvas: the spec from the environment document joined with its live status. */
export interface Resource {
  id: ID;
  environmentId: ID;
  kind: ResourceKind;
  name: string;
  /** DNS label (RFC 1123), unique in the environment; derived from the name unless set. */
  hostname: string;
  /** No hostname was set: `hostname` is derived from the name and follows renames. */
  hostnameAuto?: boolean;
  icon: Icon;
  source?: { image?: string; repo?: string; branch?: string };
  /** Public URL, if any. */
  url?: string;
  /** Services: web domains of the applied configuration (not staged edits), generated first, then custom (D75). Absent from older servers. */
  appliedDomains?: AppliedDomain[];
  /** Private address inside the environment network: `<hostname>.internal`. */
  internalHost: string;
  /** Services: the port it serves HTTP on (its PORT), where web domains without a targetPort go. Absent from older servers. */
  httpPort?: number;
  position: { x: number; y: number };
  /** Attached volumes in mount order, at most `limits.serviceVolumes`. Each draws one tab under the card. */
  volumes: Volume[];
  /** Mounted single files (D24), in tab order, after the volumes. Absent from older servers. */
  files?: FileView[];
  /** Volumes only: space used and size. */
  usedBytes?: number;
  usage?: VolumeUsageState;
  sizeBytes?: number;
  /** Volumes only: its size group (D48). */
  sizeGroup?: ID;
  /** Resource ids this one references through its variables (derived by the server, read-only). */
  references: ID[];
  /** What the node shows, or undefined if never deployed. */
  status?: ResourceStatus;
  /** JSON Schema of this resource's binding/config, for the Settings tab. Not sent per resource (D87): attached from EnvironmentView.configSchemas by kind. */
  configSchema?: JsonSchema;
  config?: Record<string, unknown>;
  /** Services it waits for before it deploys and starts (deploy gates). Absent from older servers. */
  dependsOn?: Dependency[];
  /** What its router can't serve now (D78): a TCP/UDP port that can't be opened, a route left out as invalid. Live: routes.status events. */
  routeErrors?: RouteError[];
  /** States of the public TCP/UDP ports a running deployment serves (D98). A port of the settings that is missing is not deployed or not running. Live: routes.status events. */
  routePorts?: RoutePort[];
  /** It is on its way to the server that one of its public ports opens on (D438). Live: port.switch.updated events. */
  portSwitch?: PortSwitch;
  /** Its own bindings, aspect → component instance id (D136); `backend` is the container backend. An absent aspect inherits the default. */
  bindings?: Record<string, string>;
  /** Its place in a high-availability group (D360); `of` is the group's database. Absent: a resource of its own. */
  ha?: { of: ID; part: "database" | "member" | "voter" | "proxy" | "reader" | "volume"; alias?: string };
}

/** GET /v1/resources/{id}/backends (D136): the container backends a resource can run on. */
export interface BackendChoices {
  /** Its own binding (your draft); absent: it inherits the default. */
  bound?: ID;
  /** What it runs on when it binds none, and where that comes from. */
  default: { id?: ID; name?: string; from?: "environment" | "setting" | "default" | "only" };
  /** The instance its serving deployment runs on. */
  serving?: ID;
  /** The volume driver it names (bindings.volumeDriver, your draft); absent: Kild picks. */
  boundDriver?: ID;
  /** The volume driver the data of its volumes is with. */
  servingDriver?: ID;
  /** It runs in a Kubernetes cluster: the command that opens a shell in it with your own kubeconfig. */
  kubectl?: string;
  options: BackendOption[];
}

export interface BackendOption {
  id: ID;
  name: string;
  /** c/container, c/gvisor, c/docker… */
  component: string;
  /** The component's display name, e.g. "gVisor sandboxes". */
  title?: string;
  description?: string;
  icon?: string;
  provides: string[];
  state?: string;
  enabled: boolean;
  isDefault: boolean;
  agent?: boolean;
  /** It can run this resource; otherwise `reason` says why and how to fix it. */
  usable: boolean;
  reason?: string;
  /** It can run it, but switching has consequences worth knowing first. */
  warnings: string[];
  /** The volume driver it gets on this backend when it names none. */
  driver?: ID;
  /** The volume drivers this backend can mount from; none when it keeps volumes itself. */
  drivers?: DriverOption[];
}

export interface DriverOption {
  id: ID;
  name: string;
  /** v/dir, v/zfs, v/image… */
  component: string;
  title?: string;
  usable: boolean;
  reason?: string;
  warnings: string[];
}

/** The state of a public TCP or UDP port a running deployment serves, from the last route sync (D98). */
export interface RoutePort {
  kind: "tcp" | "udp";
  /** The public port. */
  port: number;
  /** listening: open, the app answered or nothing tried yet; no_replica: nothing running behind it; asleep: a sleeping service's port that nothing wakes it by; starting: the app does not listen yet, and still has its health check timeout, or the server it goes through is opening it; refusing: the app refused the last connection, or does not listen in time; proxied: nobody can connect by its name, which leads to Cloudflare's proxy or a tunnel (websites only); unreachable: nobody from outside gets to it, or the server it goes through is away; closed: closed on purpose, only its HTTP addresses reach it; error: not open or the router can't be reached. */
  state: "listening" | "no_replica" | "asleep" | "starting" | "refusing" | "proxied" | "unreachable" | "closed" | "error";
  /** What is happening, why, and how to fix it. */
  message: string;
  /** The server it is open on instead of this one (D436): a node's id, and its name. */
  via?: string;
  viaName?: string;
  /** Where people connect, host:port; absent while the server does not know. */
  address?: string;
  /** Only when proxied: the name is also Kild's own address, so its record has to stay. */
  nameShared?: boolean;
  /** Only when proxied or unreachable: the state it would have if people got to it, and that state's message. */
  appState?: "listening" | "starting" | "refusing";
  appMessage?: string;
  endpoints: number;
  listenAddresses?: string[];
  lastError?: string;
  lastErrorAt?: string;
  lastOkAt?: string;
  connections: number;
  active: number;
  refused: number;
  proxyProtocol?: boolean;
  router: string;
  checkedAt: string;
}

/** One step of a port's connection test. */
export interface PortCheck {
  name: string;
  result: "ok" | "failed" | "skipped";
  detail?: string;
}

/** The outcome of a connection test (POST /v1/resources/{id}/ports/{kind}/{port}/test). */
export interface PortTest {
  kind: "tcp" | "udp";
  port: number;
  state: RoutePort["state"] | "not_running";
  message: string;
  checks: PortCheck[];
  /** How to reach it from elsewhere (WSL, firewalls). */
  hints?: string[];
  status?: RoutePort;
  at: string;
}

/** A route of a service its router can't serve (D78). */
export interface RouteError {
  /** http: the web domains going to `port` (a container port); tcp/udp: the public port `port`. */
  kind: "http" | "tcp" | "udp";
  port: number;
  /** What is wrong, why and how to fix it, as the router says. */
  message: string;
}

/** One "starts after" rule, as Docker Compose depends_on conditions; empty condition: healthy. */
export interface Dependency {
  service: ID;
  condition?: "" | "started" | "healthy" | "completed";
}

/**
 * A resource's status: the newest deployment, unless it failed while an older
 * one serves (then the serving one, with lastDeployFailed). Computed by the server.
 */
export interface ResourceStatus {
  state: DeploymentState;
  deploymentId: ID;
  message?: string;
  since: ISODate;
  /** The newest deployment failed or crashed; `deploymentId` (older) still serves. */
  lastDeployFailed?: boolean;
  failedDeploymentId?: ID;
  /** The serving deployment's process is restarting (same deployment). */
  restarting?: boolean;
  /** Failed because a service it depends on failed: that service's name (D80). It redeploys once that one runs again. */
  blockedBy?: string;
}

/** Why a wire exists (D42: wires are derived, never drawn). */
export type WireSource = "vars" | "traffic";

/** A wire between two resources. a < b lexically, like live.proto's Wire. */
export interface WireRef {
  a: ID;
  b: ID;
  /** Variable references, observed traffic, or both. */
  sources: WireSource[];
  /** The variables that reference the other end. */
  refs?: { from: ID; key: string }[];
  /** Last traffic between the two; a traffic-only wire goes away `net.wires.traffic_ttl` after it. */
  lastSeen?: ISODate;
}

/** One live traffic pair, as sent in `wires.traffic` events: the env's whole set each time. */
export interface TrafficPair {
  a: ID;
  b: ID;
  lastSeen: ISODate;
}

export interface Variable {
  name: string;
  /** Undefined for sealed variables. */
  value?: string;
  sealed: boolean;
  shared?: boolean;
  /** Platform-provided (KILD_*); read-only. */
  platform?: boolean;
  scope: "build" | "run" | "both";
}

export type ChangeOp = "create" | "update" | "delete";

/** One staged change, shown in the review sheet. */
export interface StagedChange {
  /** The resource id for creates and deletes, `<resourceId>:<JSON Pointer>` for one edited field. */
  id: ID;
  resourceId: ID;
  resourceName: string;
  op: ChangeOp;
  /** Dotted path inside the resource ("variables.PORT", "name", "icon"). */
  path: string;
  before?: unknown;
  after?: unknown;
  summary: string;
  /** What applying it needs (D74): none applies at once, restart reuses the running image, deploy builds. */
  impact?: Impact;
  /** before and after name what is in their files by digest only (D455): panel/ops.ts wholeChanges has them whole. */
  partial?: boolean;
}

/** What applying a change needs (D74, src/lib/impact.ts). */
export type Impact = "none" | "restart" | "deploy";

/** The raw document diff (what `kild plan` shows), exactly as the server sends it. */
export type { DocumentDiff, FieldChange } from "@/gen/api/types.gen";

export interface Changeset {
  id: ID;
  environmentId: ID;
  /** Whose draft this is. Every user has their own draft per environment. */
  authorId?: ID;
  /** The author's name and avatar (every member sees it; no users list needed). */
  author?: Author;
  updatedAt?: ISODate;
  baseRevision: number;
  state: "draft" | "applied" | "discarded";
  message?: string;
  changes: StagedChange[];
  diff?: DocumentDiff;
  /** The most any change needs: Deploy turns into Restart, or Apply (D74). */
  impact?: Impact;
}

/** Everything the canvas needs for one environment, in one request (no N+1). */
export interface EnvironmentView {
  environment: Environment;
  resources: Resource[];
  wires: WireRef[];
  /** Limits the canvas checks before the server would refuse. */
  limits?: {
    serviceVolumes: number;
    /** The volume driver blocks writes at a size group's max (D48); false: it only tracks usage. */
    sharedQuota?: boolean;
    /** Files one service can mount (limits.service.files). */
    serviceFiles?: number;
    /** The largest file that can be mounted (limits.file.max_bytes). */
    fileMaxBytes?: number;
    /** Folder new file mounts start in (ui.files.default_dir). */
    fileDefaultDir?: string;
  };
  /** Size groups (D48); absent when the server has none yet. */
  sizeGroups?: SizeGroup[];
  /** Files several services mount (D24), by name. Absent from older servers. */
  sharedFiles?: SharedFileView[];
  /** Your draft. */
  changeset: Changeset | null;
  /** Changes you stage that need nothing (impact none) apply at once (envs.changes.instant_apply and approvals, D74). */
  instantApply?: boolean;
  /** Other members' drafts in this environment: in the snapshot, then kept current by live `changeset.updated` events. */
  otherDrafts?: Changeset[];
  /** Head seq of the env topic when this snapshot was taken; subscribe from here. */
  seq: number;
  /** Each shown kind's config schema, once (D87); resources get theirs attached by kind. */
  configSchemas?: Partial<Record<ResourceKind, JsonSchema>>;
}

/** core/component State (docs/04-component-system.md "Lifecycle"). */
export type ComponentState =
  | "created"
  | "starting"
  | "handshake"
  | "negotiating"
  | "configuring"
  | "healthy"
  | "serving"
  | "reconfiguring"
  | "draining"
  | "stopped"
  | "backoff"
  | "degraded";

export interface ComponentInstance {
  /** Only in the answer to making it the default: what that means for what runs now. */
  warning?: string;
  id: ID;
  kind: string; // "c", "b", "net"…
  component: string; // "c/container"
  version?: string;
  name: string;
  /** Its own icon; absent: the catalog's (ComponentCatalogItem.icon). */
  icon?: Icon;
  isDefault: boolean;
  /** false: kept stopped, also across server restarts. */
  enabled: boolean;
  state: ComponentState;
  stateMessage?: string;
  lastError?: string;
  /** When the next restart is due while backing off. */
  nextRetryAt?: ISODate;
  restarts: number;
  config: Record<string, unknown>;
  /** JSON pointers of the secrets it has stored: config leaves them out (never sent back). */
  secretsSet?: string[] | null;
  configSchema: JsonSchema;
  capabilities?: Record<string, unknown>;
  updatedAt: ISODate;
  /** Run by the kild agent (root) on this host, id agent:<name>: its lifecycle follows the agent; configure goes through it. */
  agent?: boolean;
  /** The node whose agent runs it (D350). Absent: the server's own machine. */
  node?: string;
  nodeName?: string;
  /** Its node did not answer in time: this is its last known state. */
  stale?: boolean;
  /** Set when the config can't be changed here: why, and how to change it. */
  configNote?: string;
  /** Set when this instance can't work where it runs: why, and the steps that fix it. */
  fix?: string;
  /** Published support tier (D99): official, verified, community or experimental. */
  tier?: import("@/components/api").Tier;
  /** The drop-in package it runs from; absent for built-in components. */
  package?: import("@/components/api").PackageRef | null;
  /** Set for a component in WebAssembly: what holds it (D367). */
  sandbox?: import("@/components/api").ComponentSandbox;
  /** What its component needs on the host it runs on, checked there (D114); only on GET /v1/components/{id}. */
  requirements?: import("@/components/requirements").RequirementReport;
}

/** A component that can be added: Components › Add builds its form from the schema. */
export interface ComponentCatalogItem {
  component: string;
  displayName: string;
  description?: string;
  /** A Lucide name, or "svgl:<slug>" for a logo. */
  icon?: string;
  docsUrl?: string;
  schema: JsonSchema;
  defaults: Record<string, unknown>;
  /** What it needs on the host it would run on, checked there, with install commands (D114). */
  requirements?: import("@/components/requirements").RequirementReport;
  /** Why it cannot run on this server's processor, and what to use instead. */
  unavailable?: string;
}

/** What happened to one component setup or "Add missing" asked for. */
export interface ComponentApplyResult {
  component: string;
  id?: ID;
  status: "created" | "existing" | "failed";
  error?: string;
}

export interface ComponentTransition {
  from: ComponentState;
  to: ComponentState;
  at: ISODate;
  message?: string;
}

/** A JSON Schema with Kild's UI extensions (x-ui, x-secret, x-action). */
export interface JsonSchema {
  type?: "object" | "string" | "number" | "integer" | "boolean" | "array";
  title?: string;
  description?: string;
  default?: unknown;
  enum?: unknown[];
  /** Typical values: string fields offer them as autocomplete suggestions. */
  examples?: unknown[];
  properties?: Record<string, JsonSchema>;
  required?: string[];
  items?: JsonSchema;
  minimum?: number;
  maximum?: number;
  minLength?: number;
  maxLength?: number;
  pattern?: string;
  format?: string;
  multipleOf?: number;
  /** UI hints for SchemaForm (web/src/forms). */
  "x-ui"?: {
    /**
     * "text" | "password" | "textarea" | "code" | "number" | "slider" | "segmented" | "select" | "duration" | "bytes"
     * | "richselect" (enum with x-ui.options) | "stringlist" | "cron" | "rate" (bytes/s, 0 = unlimited)
     * | "connection" (a linked value with Edit and Disconnect) | "domains" (public domains and TCP ports).
     */
    widget?: string;
    group?: string;
    order?: number;
    placeholder?: string;
    help?: string;
    advanced?: boolean;
    /** Not drawn in the form and not validated: its value has its own editor (the WAF and Webhooks tabs) or none. Kept on save. */
    hidden?: boolean;
    unit?: string;
    /** Slider snapping (multipleOf wins). */
    snap?: number;
    /** Show the field only while other fields match: `true`/`false` test truthiness, an array is "any of", else equality. Hidden fields keep their value and are not validated. */
    showIf?: Record<string, unknown>;
    /** A "Learn more" link: absolute, or a path under the ui.docs.base_url setting. */
    docs?: string;
    /** Lucide icon name (PascalCase) for connection widgets. */
    icon?: string;
    /** While the value is empty, show only a link with this label (progressive disclosure, e.g. "Add root directory"). */
    addLabel?: string;
    /** Per-option metadata for richselect. */
    options?: SchemaOption[];
    /** On an object schema: metadata of its x-ui.group sections. */
    groups?: Record<string, SchemaGroupMeta>;
  };
  /** Stored encrypted, shown as "set/unset", never returned. */
  "x-secret"?: boolean;
  /** What a change of this setting needs before it takes effect (D74); absent: deploy. */
  "x-kild-impact"?: Impact;
  /** On a form or one of its fields: the form has a "Test connection" button that calls the component's test op. */
  "x-action"?: "test";
}

export interface SchemaOption {
  value: string;
  label?: string;
  description?: string;
  badge?: string;
  badgeTone?: "accent" | "warn" | "neutral";
  docs?: string;
  /** A Lucide name, or "svgl:<slug>" for a logo. */
  icon?: string;
}

export interface SchemaGroupMeta {
  /** Lucide icon name (PascalCase). */
  icon?: string;
  description?: string;
  docs?: string;
  /** Lower comes first; groups without one keep first-seen order after those with one. */
  order?: number;
  /** Starts folded. */
  collapsed?: boolean;
}

/** A web domain a service answers on in its applied configuration (D75). */
export interface AppliedDomain {
  kind: "generated" | "custom";
  host: string;
}

/** One public endpoint of a service (the "domains" widget's items). */
export interface PublicDomain {
  kind: "generated" | "custom" | "tcp" | "udp" | "tunnel";
  /** Hostname; for tcp and udp the public proxy host. */
  host: string;
  /** tcp and udp: the port inside the service traffic goes to. On web domains, only older entries have it (then the service's PORT when it sets no PORT variable). */
  port?: number;
  /** tcp and udp: the public port on the proxy host. Omit (or 0) and the server allocates one, then keeps it. */
  publicPort?: number;
  /** generated and custom: the port inside the service this domain reaches. Omit (or 0) for the service's PORT (D73). */
  targetPort?: number;
  /** tunnel: the exposure instance (n/cf, n/ts) that publishes host, with no public port (D88). */
  exposure?: string;
  /** tcp: connections reach the app with a PROXY protocol v2 header carrying the client's address (D98). */
  proxyProtocol?: boolean;
  /** tcp: the router does not listen on publicPort; only the service's HTTP addresses reach it. */
  closed?: boolean;
  /** generated: the publisher the name was made under (D126): "router" or an n/cf or n/ts instance id. Staged with no host, the server makes the name under its base. tcp and udp: the server the port is open on instead of this one, a node's id (D436). */
  via?: string;
}

export interface ApiProblem {
  type?: string;
  title: string;
  status: number;
  detail?: string;
}

// ---- variable reference catalog (GET /v1/environments/{id}/variables/catalog) ----

export type CatalogKeyKind = "user" | "export" | "platform" | "shared";

/** One value a reference can point at. `value` is raw (may hold ${{ }}) and absent when sealed. */
export interface CatalogKey {
  name: string;
  kind: CatalogKeyKind;
  description?: string;
  value?: string;
  sealed: boolean;
  /** Railway name of a platform value (RAILWAY_…), accepted in references too. */
  alias?: string;
}

export interface CatalogResource {
  id: ID;
  name: string;
  /** What to write in `${{ ref.KEY }}`: the name when it is a plain token, else the hostname. */
  ref: string;
  kind: string;
  icon: Icon;
  hostname: string;
  keys: CatalogKey[];
}

export interface CatalogFunction {
  name: string;
  signature: string;
  description: string;
  params: { name: string; description: string; optional?: boolean; default?: string }[];
}

/** Everything a variable value in an environment can reference (your draft included). */
export interface VariableCatalog {
  environmentId: ID;
  resources: CatalogResource[];
  shared: CatalogKey[];
  functions: CatalogFunction[];
}
