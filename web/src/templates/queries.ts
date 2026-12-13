// Query keys and hooks for templates. The gallery is fetched once and filtered
// on the client (it is small and search must feel instant); previews are
// debounced, cancelled when the input changes, and keep the last plan on
// screen while the next one loads, so the card never jumps.
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import type { ID } from "@/api/types";
import { useSetting } from "@/settings/store";
import { templatesApi } from "./api";
import type { DeployTemplateInput } from "./types";

export const tk = {
  all: ["templates"] as const,
  list: ["templates", "list"] as const,
  one: (id: string) => ["templates", "one", id] as const,
  preview: (envId: ID, input: string) => ["templates", "preview", envId, input] as const,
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
