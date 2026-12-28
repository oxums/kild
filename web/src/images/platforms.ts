// Which CPU architectures an image has builds for (core/api/ops_image_platforms.go),
// said where it is chosen: the Source card, the Architecture picker and the
// review of staged changes. Without an answer (no network, a private image, an
// older server) nothing is shown: unknown is not missing.
import { useQuery } from "@tanstack/react-query";
import { projectsQuery, useChangeset } from "@/api/queries";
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
  /** What the image has builds for, such as linux/arm64. */
  platforms: string[];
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
  /** What it has builds for, such as linux/arm64. */
  platforms: string[];
  /** The image has no build for the architecture asked for: what to do. */
  missing?: string;
  /** The registry that wants a login for it, and Kild has none that works. */
  loginHost?: string;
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

export const useProjectOf = (envId: string) => useQuery({ ...projectsQuery, select: (d) => d.environments.find((e) => e.id === envId)?.projectId ?? "" }).data;

/** What to say about `image` on `architecture` ("default": the project's); nothing while nobody knows. */
export function useImageAnswer(envId: string, image: string, architecture: string): Partial<Pick<ImagePlatforms, "missing" | "loginHost" | "platforms">> {
  const projectId = useProjectOf(envId);
  const env = useEnvironmentImages(envId, !!image).data;
  const typed = useDebounced(image.trim(), useSetting("ui.forms.error_delay"));
  const arch = architecture && architecture !== "default" ? architecture : (env?.architecture ?? "");
  const q = useQuery({
    queryKey: ["image-platforms", typed, arch, projectId],
    queryFn: async ({ signal }) => (bootMode() === "mock" ? (await mock()).imagePlatforms(typed, arch) : get<ImagePlatforms>(`/v1/images/platforms?${new URLSearchParams({ ref: typed, architecture: arch, projectId: projectId! })}`, signal)),
    enabled: !!env && !!typed && !!arch && !!projectId,
    staleTime: 60_000,
    retry: false,
  });
  if (typed !== image.trim() || !q.data) return {};
  return { missing: env?.warn ? q.data.missing : undefined, loginHost: q.data.loginHost, platforms: q.data.platforms };
}

/** The best of what an image has builds for: a machine's own processor, then one that is emulated already, then one that could be. */
export function wayToRun(choices: ArchitectureChoice[] | undefined, platforms: string[] | undefined): ArchitectureChoice | undefined {
  const has = choices?.filter((c) => platforms?.some((p) => `${p}/`.startsWith(`linux/${c.architecture}/`)));
  return has?.find((c) => c.runs === "native") ?? has?.find((c) => c.runs === "emulated") ?? has?.[0];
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
