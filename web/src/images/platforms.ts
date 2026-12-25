// Which CPU architectures an image has builds for (core/api/ops_image_platforms.go),
// said where it is chosen: the Source card, the Architecture picker and the
// review of staged changes. Without an answer (no network, a private image, an
// older server) nothing is shown: unknown is not missing.
import { useQuery } from "@tanstack/react-query";
import { useChangeset } from "@/api/queries";
import type { JsonSchema, SchemaOption } from "@/api/types";
import { bootMode } from "@/app/boot";
import { useSetting } from "@/settings/store";
import { useDebounced } from "@/templates/queries";

export interface ImageWarning {
  code: string;
  resourceId?: string;
  name: string;
  image: string;
  architecture: string;
  message: string;
}

export interface ArchitectureChoice {
  architecture: string;
  runs: "native" | "emulated" | "none";
  detail: string;
}

/** GET /v1/environments/{id}/images/platforms */
export interface EnvironmentImages {
  /** images.platforms.warn */
  warn: boolean;
  /** What "Project default" runs on. */
  architecture: string;
  architectures: ArchitectureChoice[];
  warnings: ImageWarning[];
}

/** GET /v1/images/platforms */
export interface ImagePlatforms {
  known: boolean;
  /** The image has no build for the architecture asked for: what to do. */
  missing?: string;
}

async function get<T>(path: string, signal: AbortSignal): Promise<T> {
  const res = await fetch(path, { credentials: "include", signal, headers: { Accept: "application/json" } });
  if (!res.ok) throw new Error(String(res.status)); // never shown: no answer, no warning
  return (await res.json()) as T;
}

const mock = () => import("@/mock/images");

/** Asked again when the draft changes: its images count. */
export function useEnvironmentImages(envId: string, enabled = true) {
  const draft = useChangeset(envId);
  const stamp = draft ? `${draft.id}:${draft.updatedAt ?? ""}:${draft.changes.length}` : "";
  return useQuery({
    queryKey: ["environment-images", envId, stamp], // not below qk.env: nobody who refreshes that waits for a registry
    queryFn: async ({ signal }) => (bootMode() === "mock" ? (await mock()).environmentImages(envId) : get<EnvironmentImages>(`/v1/environments/${encodeURIComponent(envId)}/images/platforms`, signal)),
    enabled: enabled && !!envId,
    staleTime: 60_000,
    placeholderData: (old) => old, // the picker and the warnings stay while it asks again
    retry: false,
  });
}

/** What to say about `image` on `architecture` ("default": the project's); "" while nobody knows. */
export function useMissingBuild(envId: string, image: string, architecture: string): string {
  const env = useEnvironmentImages(envId, !!image).data;
  const typed = useDebounced(image.trim(), useSetting("ui.forms.error_delay"));
  const arch = architecture && architecture !== "default" ? architecture : (env?.architecture ?? "");
  const q = useQuery({
    queryKey: ["image-platforms", typed, arch],
    queryFn: async ({ signal }) => (bootMode() === "mock" ? (await mock()).imagePlatforms(typed, arch) : get<ImagePlatforms>(`/v1/images/platforms?${new URLSearchParams({ ref: typed, architecture: arch })}`, signal)),
    enabled: !!env?.warn && !!typed && !!arch,
    staleTime: 60_000,
    retry: false,
  });
  return typed === image.trim() ? (q.data?.missing ?? "") : "";
}

const badge: Record<ArchitectureChoice["runs"], Pick<SchemaOption, "badge" | "badgeTone">> = {
  native: { badge: "Native", badgeTone: "neutral" },
  emulated: { badge: "Emulated", badgeTone: "warn" },
  none: { badge: "No machine", badgeTone: "warn" },
};

/** The service schema with the Architecture picker saying how each choice runs on the machines there are. */
export function withArchitectures(schema: JsonSchema, choices: ArchitectureChoice[] | undefined): JsonSchema {
  const p = schema.properties?.architecture;
  const ui = p?.["x-ui"];
  if (!choices?.length || !p || !ui?.options) return schema;
  const by = new Map(choices.map((c) => [c.architecture, c]));
  const options = ui.options.map((o) => {
    const c = by.get(o.value);
    return c ? { ...o, description: c.detail, ...badge[c.runs] } : o;
  });
  return { ...schema, properties: { ...schema.properties, architecture: { ...p, "x-ui": { ...ui, options } } } };
}
