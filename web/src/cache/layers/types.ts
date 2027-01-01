// The layer API's types (core/api/ops_layers*.go), from the generated client.
import type { Layer, LayerPreview, LayerRulesChange, LayerSelection } from "@/gen/api";
import type { NodeImage } from "../types";
import type { LayerGroup } from "@/gen/api";

export type { Layer, LayerCacheView, LayerCleanup, LayerDetail, LayerFreed, LayerGroup, LayerMap, LayerPage, LayerPreview, LayerRulesChange, LayerRulesEffect, LayerRulesView, LayerSelection, LayerService, ServiceCache, ServiceCacheClear, ServiceCacheCleared, StepRow, StepsView } from "@/gen/api";
export type { LayerRule as Rule } from "@/gen/api";
export type Kind = Layer["kind"];
/** What the map shows: layers, and pulled images among them. */
export type Shown = (Layer & { image?: undefined }) | (Omit<Layer, "kind"> & { kind: "image"; image: NodeImage });
export type ShownKind = Shown["kind"];
export type ShownGroup = Omit<LayerGroup, "top"> & { top: Shown[] };
export type Selection = LayerSelection;
export type RulesChange = LayerRulesChange;
export type Stays = LayerPreview["stays"][number];
/** What the Rules tab edits. */
export type RulesDraft = Required<Pick<RulesChange, "rules" | "limits" | "maxAgeMs" | "maxBytes" | "imagesMaxBytes">>;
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
