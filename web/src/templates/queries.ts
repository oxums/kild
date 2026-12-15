// Query keys and hooks for templates. The gallery is fetched once and filtered
// on the client (it is small and search must feel instant); previews are
// debounced, cancelled when the input changes, and keep the last plan on
// screen while the next one loads, so the card never jumps.
import { keepPreviousData, useQueries, useQuery } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import type { ID } from "@/api/types";
import { useSetting } from "@/settings/store";
import { templatesApi } from "./api";
import type { DeployTemplateInput, TemplateInput, TemplateOptions, TemplateView } from "./types";

export const tk = {
  all: ["templates"] as const,
  list: ["templates", "list"] as const,
  one: (id: string) => ["templates", "one", id] as const,
  preview: (envId: ID, input: string) => ["templates", "preview", envId, input] as const,
  options: (templateId: string, input: string, deps: string) => ["templates", "options", templateId, input, deps] as const,
};

export function useTemplates() {
  const stale = useSetting("ui.templates.list_stale");
  return useQuery({ queryKey: tk.list, queryFn: () => templatesApi.list(), staleTime: stale });
}

/** `value`, once it has stopped changing for `ms`. */
export function useDebounced<T>(value: T, ms: number): T {
  const [v, setV] = useState(value);
  useEffect(() => {
    const t = setTimeout(() => setV(value), Math.max(0, ms));
    return () => clearTimeout(t);
  }, [value, ms]);
  return ms <= 0 ? value : v;
}

/** The render preview of `input` (null: nothing to preview yet). `settling` is true while typing outpaces the debounce. */
export function useTemplatePreview(envId: ID, input: DeployTemplateInput | null) {
  const wait = useSetting("ui.templates.preview_debounce");
  const key = input ? JSON.stringify(input) : "";
  const settled = useDebounced(key, wait);
  const q = useQuery({
    queryKey: tk.preview(envId, settled),
    queryFn: ({ signal }) => templatesApi.render(envId, JSON.parse(settled) as DeployTemplateInput, signal),
    enabled: !!envId && !!settled && settled === key,
    placeholderData: keepPreviousData,
    staleTime: 30_000,
    retry: false,
  });
  return { ...q, settling: !!key && settled !== key };
}

/** A sourced input's fetch, for the form: its options (or the fallback, with why) and whether a fetch is running. */
export interface SourcedState {
  data?: TemplateOptions;
  fetching: boolean;
  error?: unknown;
}

/**
 * The options of every sourced input of t that is shown (Minecraft
 * versions…), fetched by the server for the values its sources use, so
 * changing the server type refetches them. The last list stays on screen
 * while the next one loads.
 */
export function useSourcedOptions(t: TemplateView, values: Record<string, string>, shown: (i: TemplateInput) => boolean): Record<string, SourcedState> {
  const stale = useSetting("ui.templates.options_stale");
  const sourced = t.inputs.filter((i) => i.sources?.length);
  const qs = useQueries({
    queries: sourced.map((input) => {
      const names = [...new Set((input.sources ?? []).flatMap((s) => [...(s.depends ?? []), ...namesIn(s.when), ...namesIn(s.url)]))].sort();
      const deps = Object.fromEntries(names.map((n) => [n, values[n] ?? ""]));
      return {
        queryKey: tk.options(t.id, input.name, JSON.stringify(deps)),
        queryFn: ({ signal }: { signal: AbortSignal }) => templatesApi.options({ templateId: t.id, input: input.name, values: deps }, signal),
        enabled: shown(input),
        placeholderData: keepPreviousData,
        staleTime: stale,
        retry: false,
      };
    }),
  });
  return Object.fromEntries(sourced.map((i, k) => [i.name, { data: qs[k]?.data, fetching: !!qs[k]?.isFetching, error: qs[k]?.error ?? undefined }]));
}

/** Input names a source's URL or condition mentions (${NAME}, or a bare NAME left of a comparison). */
function namesIn(s?: string): string[] {
  if (!s) return [];
  return [...s.matchAll(/\$\{([A-Za-z_][A-Za-z0-9_]*)|(?:^|[\s(!&|])([A-Za-z_][A-Za-z0-9_]*)\s*(?:==|!=|<=|>=|<|>)/g)].map((m) => (m[1] ?? m[2])!);
}
