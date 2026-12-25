// Handwritten mirror of the template API's JSON (core/api/ops_templates.go,
// core/templates/template.go and render.go). Keep in step with the Go structs.
import type { Changeset, Icon, ID, Resource } from "@/api/types";

/** A value the person deploying fills in; `${NAME}` in the template uses it. */
export interface TemplateInput {
  name: string;
  title?: string;
  description?: string;
  /** Resolved by the server: one of `options` when there are any. */
  default?: string;
  /** Allowed values, the first is the default (resolved from `setting` when it names one). */
  options?: string[];
  /** A config entry holding the options; options from it are suggestions, fixed options a closed list. */
  setting?: string;
  /** Must be filled in; a required boolean must be on (an EULA). */
  required?: boolean;
  /** "" reads as enum when there are options or sources, else string. */
  type?: "string" | "boolean" | "number" | "secret" | "enum" | "";
  /** Display label by option value. */
  labels?: Record<string, string>;
  /** A page to read before answering (licence, docs). */
  link?: string;
  /** Inputs with a group are shown together under it. */
  group?: string;
  /** A regular expression the whole value must match. */
  pattern?: string;
  min?: number;
  max?: number;
  /** Shown after a number (GiB, players). */
  unit?: string;
  placeholder?: string;
  /** Shown and used only while this condition holds (cond.ts). */
  when?: string;
  /** Where its options are fetched from (POST /v1/templates/options fetches them). */
  sources?: TemplateSource[];
  /** Options used when the source can't be fetched. */
  fallback?: string[];
}

export interface TemplateSource {
  url: string;
  path?: string;
  /** Inputs its URL uses: options are fetched again when they change. */
  depends?: string[];
  when?: string;
}

/** POST /v1/templates/options: an input's options for the values chosen so far. */
export interface TemplateOptions {
  options: string[];
  labels?: Record<string, string>;
  /** The source couldn't be used: these are the template's fallback options. */
  fallback?: boolean;
  /** Why the fallback is shown, and how to fix it. */
  reason?: string;
  url?: string;
  fetchedAt?: string;
}

export interface TemplateOptionsInput {
  templateId?: string;
  source?: string;
  input: string;
  values?: Record<string, string>;
}

/** A public domain or TCP proxy a service gets when added. */
export interface DomainSpec {
  kind: "http" | "tcp" | "udp";
  port: number;
  when?: string;
}

/** A domain in a plan: the host it gets (empty and pending while ui.forms.domains.base is unset). */
export interface PlanDomain extends DomainSpec {
  host?: string;
  publicPort?: number;
  /** Why it has no host yet, and the setting that fixes it. */
  pending?: string;
}

/** One service of a template as written, for the gallery. */
export interface TemplateService {
  key: string;
  name: string;
  kind: Resource["kind"];
  icon?: Icon;
  image?: string;
  /** Included only while this condition holds. */
  when?: string;
  domains?: DomainSpec[];
}

/** GET /v1/templates and /v1/templates/{id} (source only on the latter). */
export interface TemplateView {
  id: string;
  /** x-kild format version; 0 for plain Compose. */
  version: number;
  title: string;
  description?: string;
  /** database, starter, tool… */
  category?: string;
  tags?: string[];
  icon?: Icon;
  docs?: string;
  quickAdd?: boolean;
  order?: number;
  inputs: TemplateInput[];
  services: TemplateService[];
  source?: string;
  /** Why it cannot run on the machines there are: an image without a build for them. */
  unavailable?: string;
}

export interface PlanMount {
  /** Key of the volume resource in the plan. */
  volume: string;
  path: string;
  readOnly?: boolean;
}

/** spec.template of a resource made from a template. */
export interface TemplateMeta {
  id: string;
  version?: number;
  service?: string;
  engine?: string;
  port?: number;
  pooler?: string;
  poolerOf?: string;
  connect?: string[];
}

export interface PlanResource {
  /** The template's service key, or volume:<name>. */
  key: string;
  name: string;
  kind: Resource["kind"];
  icon?: Icon;
  image?: string;
  /** Built from this git repository (a Compose git URL build context) instead of an image. */
  git?: { repo: string; ref?: string; dir?: string; dockerfile?: string };
  config?: Record<string, unknown>;
  /** `${{ secret(n) }}` stays as written in a preview; deploy generates it. */
  variables?: Record<string, string>;
  mounts?: PlanMount[];
  /** Keys of resources it depends on. */
  dependsOn?: string[];
  /** Start condition by dependency key (healthy, started, completed). */
  conditions?: Record<string, string>;
  domains?: PlanDomain[];
  meta?: TemplateMeta;
}

/** What deploying would stage (POST …/templates/render). */
export interface TemplatePlan {
  templateId: string;
  version: number;
  resources: PlanResource[];
  /** What Kild inferred, and what was not carried over. */
  notes: string[];
}

export interface Position {
  x: number;
  y: number;
}

/** Body of render and deploy. Give templateId or source. */
export interface DeployTemplateInput {
  templateId?: string;
  /** A template or plain Compose file (YAML). */
  source?: string;
  values?: Record<string, string>;
  /** ".env" feeds ${VAR}; each env_file a service names is read from here by name. */
  envFiles?: Record<string, string>;
  /** Name of the first service. */
  name?: string;
  /** Service keys to leave out. */
  skip?: string[];
  position?: Position;
  positions?: Record<string, Position>;
  /** A resource id that gets the first service's connection variables. */
  connectTo?: ID;
  /** How to read source; auto spots Coolify templates, and Dokploy when dokployConfig is set. */
  format?: "auto" | "compose" | "coolify" | "dokploy";
  /** A Dokploy blueprint's template.toml, read with source as its docker-compose.yml. */
  dokployConfig?: string;
}

export interface ConnectedVar {
  name: string;
  value: string;
}

export interface StagedTemplate {
  plan: TemplatePlan;
  /** Resource id by plan key. */
  ids: Record<string, ID>;
  connected?: ConnectedVar[];
  changeset: Changeset | null;
}

export interface ImportEnvInput {
  content: string;
  /** Empty: the environment's shared variables. */
  resourceId?: ID;
  sealed?: string[];
  overwrite?: boolean;
}

export interface ImportEnvResult {
  added: string[];
  updated: string[];
  skipped: string[];
  changeset?: Changeset | null;
}

export interface ConnectInput {
  /** The database (may be staged). */
  from: ID;
  /** The service that gets the variables. */
  to: ID;
  /** Variable name on `to` → exported key; default: the template's connect list. */
  variables?: Record<string, string>;
}

export interface ConnectResult {
  variables: ConnectedVar[];
  changeset: Changeset | null;
}

export interface TemplateQuery {
  category?: string;
  q?: string;
  quickAdd?: boolean;
}
