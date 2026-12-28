// The layer API's types (core/api/ops_layers*.go), from the generated client.
import type { Layer, LayerPreview, LayerRulesChange, LayerSelection } from "@/gen/api";

export type { Layer, LayerCacheView, LayerCleanup, LayerDetail, LayerFreed, LayerGroup, LayerMap, LayerPage, LayerPreview, LayerRulesChange, LayerRulesEffect, LayerRulesView, LayerSelection, LayerService, StepRow, StepsView } from "@/gen/api";
export type { LayerRule as Rule } from "@/gen/api";
export type Kind = Layer["kind"];
export type Selection = LayerSelection;
export type RulesChange = LayerRulesChange;
export type Stays = LayerPreview["stays"][number];
/** What the Rules tab edits. */
export type RulesDraft = Required<Pick<RulesChange, "rules" | "limits" | "maxAgeMs" | "maxBytes">>;
/** Changes that are not saved yet, and what they began from. */
export type Unsaved = { from: RulesDraft; to: RulesDraft };

export interface LayerListInput {
  projectId?: string;
  serviceId?: string;
  kind?: Kind;
  q?: string;
  unusedHours?: number;
  sort?: "bytes" | "used";
  offset?: number;
}
export interface StepsInput {
  projectId: string;
  serviceId: string;
  architecture?: string;
  environmentId?: string;
  builds: number;
}
export interface KeepInput {
  projectId: string;
  serviceId: string;
  step: string;
  keep: "always" | "hours" | "default";
  hours?: number;
}
