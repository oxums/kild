// Handwritten mirror of the template hub and export JSON (core/api/ops_templates_hub.go,
// ops_templates_export.go, core/templates/index.go and export.go). Keep in step with the Go structs.
import type { Icon, Resource } from "@/api/types";

/** One service of a hub card, for the card and the sheet's diagram. */
export interface HubService {
  key: string;
  name: string;
  kind: Resource["kind"];
  icon?: Icon;
  image?: string;
  when?: string;
  /** Keys it starts after (the diagram's arrows). */
  dependsOn?: string[];
  /** Gets a public domain or proxy. */
  public?: boolean;
}

/** What, why and the fix, for a template that doesn't load. */
export interface HubBroken {
  what: string;
  why: string;
  fix: string;
}

/** GET /v1/templates/hub: one card. Bundled entries first, in index order; then workspaces' own. */
export interface HubEntry {
  id: string;
  title: string;
  description?: string;
  category: string;
  tags?: string[];
  icon?: Icon;
  docs?: string;
  order?: number;
  quickAdd?: boolean;
  services: HubService[];
  volumes?: number;
  buckets?: number;
  /** How many inputs its form asks, and how many must be filled in. */
  inputs?: number;
  required?: number;
  /** A workspace's own template: deploy it with its source. */
  private?: boolean;
  workspaceId?: string;
  workspaceName?: string;
  createdByName?: string;
  updatedAt?: string;
  /** Private: the file's size in bytes. */
  size?: number;
  /** Listed, not deployable. */
  broken?: HubBroken;
  /** Why it cannot run on the machines there are: an image without a build for them. */
  unavailable?: string;
}

/** A workspace's own template; `source` only when one is read. */
export interface PrivateTemplate extends HubEntry {
  source?: string;
}

/** GET /v1/templates/workspaces: where templates can be kept. */
export interface TemplateWorkspace {
  id: string;
  name: string;
  canEdit: boolean;
  maxBytes: number;
}

/** POST /v1/workspaces/{id}/templates. A bundled id gets a my- prefix; onTaken says what a taken one does. */
export interface SavePrivateInput {
  source: string;
  slug?: string;
  title?: string;
  /** rename (default): saved as -2; refuse: 409 template_exists; replace: changes the one there. */
  onTaken?: "rename" | "refuse" | "replace";
}

export type SecretChoice = "generate" | "input" | "keep";
export type SecretWhy = "sealed" | "generated" | "name" | "entropy" | "content";
export type PinMode = "tag" | "digest";

/** POST /v1/environments/{id}/template/export. */
export interface ExportInput {
  /** Resource ids, at least one. */
  services: string[];
  /** By finding key; missing ones take the finding's default. */
  secrets?: Record<string, SecretChoice>;
  pin?: PinMode;
  id?: string;
  title?: string;
  description?: string;
  category?: string;
}

/** What the export changed, flagged or left out. `detail` is a whole what/why/fix sentence. */
export interface ExportNote {
  kind: string;
  resourceId?: string;
  resource?: string;
  key?: string;
  detail: string;
}

/** One value the export treats as secret, and what it did with it. */
export interface SecretFinding {
  key: string;
  resourceId?: string;
  resource?: string;
  name: string;
  why: SecretWhy;
  choice: SecretChoice;
  /** Never offer a choice outside this list (keep is never offered for sealed values). */
  choices: SecretChoice[];
  input?: string;
  length?: number;
}

export interface ExportResult {
  source: string;
  /** How images were pinned: the request's pin, else the server's templates.export.pin. */
  pin?: PinMode;
  /** Template key by resource id. */
  keys: Record<string, string>;
  warnings: ExportNote[];
  omitted: ExportNote[];
  secrets: SecretFinding[];
}
