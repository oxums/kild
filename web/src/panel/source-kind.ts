// The Source switch in a service's Settings: Upload / Git / Image / Inline.
// It is a form-only field (sourceKind, never saved): where a service deploys
// from is what is set (resource.source repo or image, config.dockerfileInline),
// so the switch is derived from that and switching clears the other source's
// fields. Staged like any edit, so Review can still discard it.
import type { JsonSchema } from "@/api/types";

export type SourceKind = "upload" | "git" | "image" | "inline";

const HINTS: Record<SourceKind, string> = {
  upload: "Deploy a folder or a .tar.gz: drop it on the Deployments tab, or run kild up in the folder.",
  git: "Builds the repository; pushes to the branch deploy.",
  image: "Runs a prebuilt image from any registry.",
  inline: "Builds the Dockerfile below with an empty context: a Dockerfile that downloads what it needs.",
};

/** The switch's position for what is saved: an image, a repository, an inline Dockerfile; else Upload once something deployed, Git for a new service. */
export function deriveKind(v: Record<string, unknown>, deployed: boolean): SourceKind {
  if (v.image) return "image";
  if (v.repo) return "git";
  if (v.dockerfileInline) return "inline";
  return deployed ? "upload" : "git";
}

/** The draft after switching to `kind`: the other sources' fields cleared (Inline builds with the Dockerfile builder). */
export function switchKind(v: Record<string, unknown>, kind: SourceKind): Record<string, unknown> {
  const out: Record<string, unknown> = { ...v, sourceKind: kind };
  if (kind !== "image") out.image = undefined;
  if (kind !== "git") Object.assign(out, { repo: undefined, branch: undefined });
  if (kind === "image" || kind === "upload") out.dockerfileInline = "";
  if (kind === "inline") out.builder = "dockerfile";
  return out;
}

/** The service schema with the switch on top of Source and each source's fields shown only under its tab. */
export function withSourceSwitch(schema: JsonSchema, kind: SourceKind): JsonSchema {
  const props = schema.properties ?? {};
  if (!props.repo || !props.image) return schema;
  const at = (key: string, ui: Record<string, unknown>) => (props[key] ? { [key]: { ...props[key], "x-ui": { ...props[key]["x-ui"], ...ui } } } : {});
  return {
    ...schema,
    properties: {
      ...props,
      sourceKind: {
        type: "string",
        title: "Deploy from",
        description: HINTS[kind],
        enum: ["upload", "git", "image", "inline"],
        "x-ui": {
          widget: "segmented",
          group: "Source",
          order: 0,
          options: [
            { value: "upload", label: "Upload" },
            { value: "git", label: "Git" },
            { value: "image", label: "Image" },
            { value: "inline", label: "Inline" },
          ],
        },
      },
      ...at("repo", { showIf: { sourceKind: "git" } }),
      ...at("image", { showIf: { sourceKind: "image" } }),
      // In Source: the whole source under Inline, the repository's Dockerfile replaced under Git.
      ...at("dockerfileInline", { group: "Source", order: 8, showIf: { sourceKind: ["inline", "git"], builder: "dockerfile" } }),
    },
  };
}

/** A function's settings: the service Source fields (repository, image, push rules) don't apply; its Source section replaces them (D121). */
export function withoutServiceSource(schema: JsonSchema): JsonSchema {
  const props = Object.fromEntries(Object.entries(schema.properties ?? {}).filter(([, p]) => p["x-ui"]?.group !== "Source"));
  return { ...schema, properties: props };
}
