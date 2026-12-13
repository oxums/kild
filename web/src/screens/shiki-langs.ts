// Stands in for "shiki/langs" (aliased in vite.config.ts): @pierre/diffs imports that
// catalog to resolve a language, and Vite would otherwise emit a chunk for each of
// Shiki's ~300 grammars into dist, which the Go binary embeds. Diffs here are YAML only;
// a language missing from this map renders as plain text.
export const bundledLanguages = {
  yaml: () => import("shiki/langs/yaml.mjs"),
};
