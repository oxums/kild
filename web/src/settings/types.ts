// Mirrors config.Def in core/config/config.go.
export type SettingKind = "bool" | "int" | "float" | "string" | "duration" | "enum" | "color" | "json";
export type SettingScope = "instance" | "workspace" | "project" | "environment" | "user";

export interface SettingDef {
  key: string;
  kind: SettingKind;
  default: unknown;
  title: string;
  description?: string;
  group: string;
  scopes: SettingScope[] | null;
  min?: number;
  max?: number;
  step?: number;
  options?: string[];
  unit?: string;
  client: boolean;
  secret?: boolean;
  restart?: boolean;
  advanced?: boolean;
  dangerous?: boolean;
  /** What 0 means, shown instead of "0" (e.g. "No limit", "Provider default"). */
  zero?: string;
  /** A custom control for the Settings screen (e.g. "ai-provider", "ai-model", "ai-effort"). */
  widget?: string;
}

/** Mirrors config.Resolved. Source "override" carries ref.scope. */
export interface ResolvedSetting {
  key: string;
  value?: unknown;
  source: "default" | "file" | "env" | "override";
  ref?: { scope: SettingScope; id?: string };
  locked?: string;
  /** Only in the answer to a change that was saved: what it means for what runs now. */
  warning?: string;
}
