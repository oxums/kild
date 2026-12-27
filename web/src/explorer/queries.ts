// Query hooks: the schema (once), a run that refreshes once per step while
// live, and checking while typing.
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { useSetting } from "@/settings/store";
import { queryApi } from "./api";

export const qk = {
  schema: ["query", "schema"] as const,
  run: ["query", "run"] as const,
  check: ["query", "check"] as const,
  values: ["query", "values"] as const,
};

export const useQlSchema = () => useQuery({ queryKey: qk.schema, queryFn: () => queryApi.schema(), staleTime: Infinity, gcTime: Infinity });

export const RANGE_MS = { "15m": 9e5, "1h": 36e5, "6h": 216e5, "24h": 864e5, "7d": 6048e5, "30d": 2592e6 } as const;
export type QRange = keyof typeof RANGE_MS;
export const QRANGES = Object.keys(RANGE_MS) as QRange[];
export const isQRange = (v: unknown): v is QRange => typeof v === "string" && v in RANGE_MS;

export interface RunArgs {
  projectId: string;
  envId?: string;
  query: string;
  range: QRange;
  /** Exactly this stretch (ms), instead of the last range: a part zoomed into. */
  span?: Span;
  whole?: boolean;
  /** Re-run about once per step (at least ui.query.live_min_interval apart). */
  live: boolean;
  enabled?: boolean;
}

export type Span = [from: number, to: number];

/** Runs a query over the last `range`; the range moves with each refresh. */
export function useQueryRun({ projectId, envId, query, range, span, whole, live, enabled = true }: RunArgs) {
  const minLive = useSetting("ui.query.live_min_interval");
  const q = useQuery({
    queryKey: [...qk.run, projectId, envId ?? "", query, span ? span.join("-") : range, !!whole],
    queryFn: () => {
      const end = span?.[1] ?? Date.now();
      return queryApi.run(projectId, { query, environment: envId, start: span?.[0] ?? end - RANGE_MS[range], end, whole }).then((r) => ({ ...r, asked: query }));
    },
    enabled: enabled && query.trim() !== "",
    placeholderData: keepPreviousData,
    staleTime: 2_000,
    retry: (n, e) => n < 1 && !(e instanceof Error && "diagnostics" in e),
    refetchInterval: (s) => (live && s.state.data ? Math.max(s.state.data.stepMs, minLive) : false),
  });
  return q;
}

/** The query's problems, checked once typing pauses (ui.query.check_delay). */
export function useQueryCheck(projectId: string, envId: string | undefined, query: string) {
  const delay = useSetting("ui.query.check_delay");
  const [settled, setSettled] = useState(query);
  useEffect(() => {
    const t = setTimeout(() => setSettled(query), delay);
    return () => clearTimeout(t);
  }, [query, delay]);
  return useQuery({
    queryKey: [...qk.check, projectId, envId ?? "", settled],
    queryFn: () => queryApi.validate(projectId, settled, envId),
    enabled: settled.trim() !== "",
    placeholderData: keepPreviousData,
    staleTime: 60_000,
  });
}
