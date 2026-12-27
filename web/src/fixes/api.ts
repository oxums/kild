// The live catalog (GET /v1/fixes, core/api/ops_fixes.go), the checks Kild runs
// itself, pasted output (ops_fix_checks.go) and suggested fixes
// (ops_fix_suggest.go). ?mock=1 serves the bundled catalog and ./mock.
import { useQuery } from "@tanstack/react-query";
import { useMemo } from "react";
import * as sdk from "@/gen/api/sdk.gen";
import type { FixAskOutput, FixChecks, FixOutput, FixSuggestions } from "@/gen/api/types.gen";
import { useSetting } from "@/settings/store";
import { arr, backendOf, o } from "@/traces/http";
import bundled from "./catalog.gen.json";
import { builtin, compile, hintFor, type FixCommand, type FixHint, type FixPattern } from "./logic";

export type { FixAskOutput, FixChange, FixChecks, FixMachine, FixOutput, FixSuggestions, FixSuggestionView } from "@/gen/api/types.gen";

/** Where a failure happened: on the machine a deployment failed on, or on a named one ("server" is Kild's own). */
export type FixPlace = { deployment: string } | { node: string };

export interface FixesApi {
  catalog(): Promise<FixPattern[]>;
  /** Every check, on which machine they would run, and why they can't. */
  checks(at: FixPlace): Promise<FixChecks>;
  /** Runs a command's check there. Aborting ends it. */
  run(at: FixPlace, c: FixCommand, signal: AbortSignal): Promise<FixOutput>;
  /** What a person pasted, read as the output of the command. */
  read(at: FixPlace, c: FixCommand, text: string): Promise<FixOutput>;
  /** What was suggested before; asks nobody. */
  suggestions(deployment: string): Promise<FixSuggestions>;
  /** Asks the model once. */
  suggest(deployment: string, outputs: FixAskOutput[]): Promise<FixSuggestions>;
}

const live: FixesApi = {
  catalog: async () => arr((await sdk.listFixes({ ...o })).data.patterns) as FixPattern[],
  checks: async (at) => (await sdk.listFixChecks({ ...o, query: at })).data,
  run: async (at, c, signal) => (await sdk.runFixCheck({ ...o, signal, path: { id: c.check! }, body: { ...at, ...(c.port && { port: Number(c.port) }) } })).data,
  read: async (at, c, text) => (await sdk.readFixOutput({ ...o, body: { text, check: c.check, ...("deployment" in at && at) } })).data,
  suggestions: async (id) => (await sdk.getFixSuggestions({ ...o, path: { id } })).data,
  suggest: async (id, outputs) => (await sdk.suggestFixes({ ...o, path: { id }, body: { outputs } })).data,
};

export const { api: fixesApi, setOverride: setFixesApi } = backendOf<FixesApi>(live, async () => ({ catalog: async () => bundled as FixPattern[], ...(await import("./mock")).mockFixes }));

/** The "How to fix" hint for a message (null when off, unknown, or the message quotes its own fix). */
export function useFixHint(message: string | null | undefined): FixHint | null {
  const on = useSetting("ui.fixes.enabled");
  // The bundled catalog answers at once; the server's (with plugin patterns) replaces it when loaded.
  const q = useQuery({ queryKey: ["fixes"], queryFn: () => fixesApi.catalog(), staleTime: Infinity, gcTime: Infinity, retry: false, enabled: on && !!message });
  const list = useMemo(() => (q.data?.length ? compile(q.data) : builtin), [q.data]);
  return useMemo(() => (on ? hintFor(message, list) : null), [on, message, list]);
}

/** Where a card's checks would run, and whether they can. One request for all commands of a card. */
export function useChecks(at: FixPlace | undefined, enabled: boolean) {
  return useQuery({ queryKey: ["fixes", "checks", at], queryFn: () => fixesApi.checks(at!), enabled: enabled && !!at, staleTime: 30_000, retry: false });
}
