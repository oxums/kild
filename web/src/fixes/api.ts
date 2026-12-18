// The live catalog (GET /v1/fixes, core/api/ops_fixes.go). ?mock=1 serves the bundled one.
import { useQuery } from "@tanstack/react-query";
import { useMemo } from "react";
import * as sdk from "@/gen/api/sdk.gen";
import { useSetting } from "@/settings/store";
import { arr, backendOf, o } from "@/traces/http";
import bundled from "./catalog.gen.json";
import { builtin, compile, hintFor, type FixHint, type FixPattern } from "./logic";

export interface FixesApi {
  catalog(): Promise<FixPattern[]>;
}

const live: FixesApi = { catalog: async () => arr((await sdk.listFixes({ ...o })).data.patterns) as FixPattern[] };

export const { api: fixesApi, setOverride: setFixesApi } = backendOf<FixesApi>(live, async () => ({ catalog: async () => bundled as FixPattern[] }));

/** The "How to fix" hint for a message (null when off, unknown, or the message quotes its own fix). */
export function useFixHint(message: string | null | undefined): FixHint | null {
  const on = useSetting("ui.fixes.enabled");
  // The bundled catalog answers at once; the server's (with plugin patterns) replaces it when loaded.
  const q = useQuery({ queryKey: ["fixes"], queryFn: () => fixesApi.catalog(), staleTime: Infinity, gcTime: Infinity, retry: false, enabled: on && !!message });
  const list = useMemo(() => (q.data?.length ? compile(q.data) : builtin), [q.data]);
  return useMemo(() => (on ? hintFor(message, list) : null), [on, message, list]);
}
