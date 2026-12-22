// ---- helpers ----
// Plain functions that only build data: they never talk to a server. Syntax that types alone can erase, so Node runs
// this file as it is (https://nodejs.org/api/typescript.html).

/** A variable: its value (it may hold ${{ service.NAME }} references), or an object with a scope or a secret. */
export type Variable = string | VariableObject;

/** Which component instance does what, by aspect. Unset aspects are inherited. */
export type Bindings = Partial<Record<Aspect, ComponentId>>;

/** A volume mounted into a resource. */
export interface Mount {
  /** The volume, or its key. */
  volume: Resource | string;
  mountPath: string;
  readOnly?: boolean;
}

/** What every resource takes, whatever its kind. */
export interface ResourceInput<Config> extends ResourceFields {
  /** Where the code comes from: image("nginx:1.29") or repo("github.com/acme/web", "main"). */
  source?: Source;
  /** The kind's settings, the same as on its Settings tab. */
  config?: Config;
  /** Parts of the spec beside source and config, as kild pull writes them. */
  spec?: Record<string, unknown>;
}

/** A resource, made by service(), database() and the others. Return it from defineProject's function to manage it. */
export interface Resource {
  /** Its key: the private hostname (<key>.internal). */
  readonly key: string;
  /** A reference to one of its variables, e.g. db.ref("DATABASE_URL"). */
  ref(name: string): string;
}

/** The environment the function is called for. */
export interface Env<E extends string = string> {
  /** The environment's name ("pr" for the PR environments' block). */
  readonly name: E | "pr";
  /** Whether this is the environment named production. */
  readonly isProduction: boolean;
  /** Whether this call describes PR environments (the pr option). */
  readonly isPR: boolean;
  /** What kild is doing: plan, apply or pull. */
  readonly command: string;
  /** Whether this is one of these environments. */
  is(...names: (E | "pr")[]): boolean;
  /** The value for this environment, else default, else undefined (the field is left out). */
  pick<T>(values: { default: T } & { [K in E | "pr"]?: T }): T;
  pick<T>(values: { [K in E]: T } & { pr?: T }): T;
  pick<T>(values: { [K in E | "pr"]?: T }): T | undefined;
}

/** A resource, or a false value to leave one out: env.is("production") && analytics. */
export type Item = Resource | false | null | undefined;

/** The whole environment, when it has more than resources. */
export interface EnvironmentBody {
  resources?: readonly Item[];
  sharedVariables?: Record<string, Variable | undefined>;
  bindings?: Bindings;
  volumeGroups?: Record<string, VolumeGroup | undefined>;
  sharedFiles?: Record<string, SharedFile | undefined>;
}

export interface ProjectOptions<E extends string> {
  /** The project, by name or id. Default: the linked project. */
  project?: string;
  /** The project's workspace, by name or id, when project names clash. */
  workspace?: string;
  /** The environments this file manages. Others are never touched. */
  environments: readonly E[];
  /** Also call the function for PR environments (env.isPR). */
  pr?: boolean;
  /** The project's automations, by name. With this option the file manages all of them. */
  automations?: Record<string, Automation>;
}

/** What starts an automation. */
export type AutomationTrigger =
  | { type: "event"; events: string[]; environments?: string[] }
  | { type: "schedule"; schedule: string; timezone?: string }
  | { type: "incoming" };

/** A trigger, a prompt, a pull request. */
export interface Automation {
  /** Where its coding tasks live. */
  environment: string;
  /** Left out: as it is, and a new one is off. */
  enabled?: boolean;
  triggers: AutomationTrigger[];
  prompt: string;
  workspace: { repository: string; baseBranch?: string; source?: string; image?: string; setup?: string };
  /** US dollars per calendar month. */
  budgetUsd?: number;
}

type Built = readonly Item[] | EnvironmentBody;

const PROJECT = Symbol.for("kild.project");
const RESOURCE = Symbol.for("kild.resource");

/** Keys another resource refers to through ref() or a mount, with the line: kild checks that they are returned. */
const used = new Map<string, string>();

/** The file:line:column that called into this file. */
function caller(): string {
  for (const line of (new Error().stack ?? "").split("\n")) {
    const at = /(?:\(|at (?:async )?)((?:file:\/\/|[A-Za-z]:[\\/]|\/).+:\d+:\d+)\)?$/.exec(line.trim())?.[1];
    if (at && !/[\\/]kild\.gen\.ts:/.test(at)) return at;
  }
  return "";
}

function problem(message: string, fix: string): Error {
  return Object.assign(new Error(message), { kildFix: fix, kildAt: caller() });
}

/** Describes a project: the function is called once per environment and returns that environment's resources. */
export function defineProject<const E extends string>(options: ProjectOptions<E>, build: (env: Env<E>) => Built | Promise<Built>): unknown {
  const run = (name: string, isPR: boolean, command: string) => {
    const pick = (values: Record<string, unknown>) => (Object.hasOwn(values, name) ? values[name] : values.default);
    const env = { name, isPR, command, isProduction: !isPR && name === "production", is: (...names: string[]) => names.includes(name), pick };
    return build(env as unknown as Env<E>);
  };
  return { [PROJECT]: 1, options, run, used, at: caller() };
}

function make(kind: string, key: string, input: ResourceInput<unknown>, extra: Resource[] = []): Resource {
  const { source, config, spec, volumes, ...rest } = input;
  const mounts = volumes?.map((m) => {
    if (typeof m.volume === "string") return m;
    used.set(m.volume.key, caller());
    return { ...m, volume: m.volume.key };
  });
  const body = { kind, ...rest, volumes: mounts, spec: source || config || spec ? { ...spec, source, config } : undefined };
  const ref = (name: string) => {
    used.set(key, caller());
    return "${{ " + key + "." + name + " }}";
  };
  return { key, ref, [RESOURCE]: { body, extra, at: caller() } } as Resource;
}

/** A container image, e.g. image("ghcr.io/acme/web:1.4"). */
export function image(reference: string): Source {
  return { image: reference };
}

/** A Git repository, e.g. repo("github.com/acme/web", "main"). */
export function repo(url: string, branch?: string): Source {
  return { repo: url, branch };
}

/**
 * A secret variable. secret() keeps the stored value; secret("${{ secret(32) }}") generates one on the first apply and
 * keeps it. The value itself never goes here: read it with fromEnv("NAME").
 */
export function secret(generator?: string): VariableObject {
  if (generator !== undefined && !/\$\{\{[^}]*\([^}]*\)\s*\}\}/.test(generator)) {
    throw problem("secret() was given a value. A secret's value is never written in the file.",
      'Read it from your environment with fromEnv("NAME"), generate it once with secret("${{ secret(32) }}"), or keep the stored one with secret().');
  }
  return { secret: true, value: generator };
}

/** A secret variable whose value kild reads from this machine's environment and sends sealed; it is never in a plan. */
export function fromEnv(name: string): VariableObject {
  return { secret: true, fromEnv: name };
}

interface TemplateData {
  image: string;
  icon?: Icon;
  config?: Record<string, unknown>;
  variables?: Record<string, Variable>;
  volumes?: { name: string; mountPath: string; config?: Record<string, unknown> }[];
  meta: Record<string, unknown>;
}

/** Fills a database from one of the templates below; what the file says wins. Its volumes come with it, as <key>-<name>. */
function fromTemplate(key: string, id: string, input: ResourceInput<DatabaseConfig>): Resource {
  const t = Object.hasOwn(databaseTemplates, id) ? databaseTemplates[id] : undefined;
  if (!t) {
    throw problem("There is no database template " + JSON.stringify(id) + " in kild.gen.ts (it has " + Object.keys(databaseTemplates).join(", ") + ").",
      "Pick one of those. If it was added to the server later, refresh the types: kild types");
  }
  const made = input.volumes ? [] : (t.volumes ?? []).map((v) => ({ mountPath: v.mountPath, volume: volume(key + "-" + v.name, { config: v.config }) }));
  const set = <T extends object>(o?: T) => Object.fromEntries(Object.entries(o ?? {}).filter(([, v]) => v !== undefined)) as T; // env.pick without a match
  return make("database", key, {
    ...input,
    icon: input.icon ?? t.icon,
    source: input.source ?? image(t.image),
    config: { ...t.config, ...set(input.config) },
    variables: { ...t.variables, ...set(input.variables) },
    volumes: input.volumes ?? made,
    spec: { template: t.meta, ...input.spec },
  }, made.map((m) => m.volume));
}
