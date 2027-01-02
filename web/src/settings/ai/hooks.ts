// Shared state of Settings → AI: the providers at the edited scope, each
// provider's health (a test re-run every ui.ai.health_interval while the page
// is visible), and the setting values the pickers depend on.
import { useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useEffect } from "react";
import { parseScope } from "../links";
import { useResolvedSetting, useSetting, useSettingDef } from "../store";
import { aiApi, aiKeys, type AIProvider, type AIProviders, type AIScope, type AITestResult } from "./api";
import { pickProvider } from "./logic";

/** ?scope=workspace:<id> → the chain the providers endpoint resolves selections for. */
export function chainOf(scope: string | undefined): AIScope {
  const s = parseScope(scope);
  if (!s?.id) return {};
  return s.scope === "workspace" ? { workspaceId: s.id } : s.scope === "project" ? { projectId: s.id } : s.scope === "environment" ? { environmentId: s.id } : {};
}

export function useAiProviders(scope: string | undefined) {
  const chain = chainOf(scope);
  return useQuery({ queryKey: aiKeys.providers(chain), queryFn: () => aiApi.providers(chain), staleTime: 30_000, retry: false });
}

/** A setting's value as a string ("" when unset); works before the server's defs arrive. */
export function useStringSetting(key: string): string {
  const r = useResolvedSetting(key);
  const def = useSettingDef(key);
  const v = r?.value !== undefined ? r.value : def?.default;
  return typeof v === "string" ? v : "";
}

/** A numeric setting that may not be in this build's generated defs yet. */
export function useNumberSetting(key: string, fallback: number): number {
  const r = useResolvedSetting(key);
  const def = useSettingDef(key);
  const v = r?.value !== undefined ? r.value : def?.default;
  return typeof v === "number" ? v : fallback;
}

/** What asks a model. All others fall back to the assistant's choice. access: whether a coding sandbox may reach a host. */
export type Use = "assistant" | "coding" | "query" | "access";
/** Each use's settings: <prefix>instance, <prefix>model and <prefix>effort. */
export const PREFIX: Record<Use, string> = { assistant: "ai.", coding: "ai.coding.", query: "assistant.query.", access: "coding.access." };
export const familyOf = (key: string): Use => (["coding", "query", "access"] as const).find((use) => key.startsWith(PREFIX[use])) ?? "assistant";

/** The provider a use asks at this scope, as the settings resolve now. */
export function useSelectedProvider(items: readonly AIProvider[] | undefined, use: Use): AIProvider | undefined {
  const assistant = useStringSetting("ai.instance");
  const own = useStringSetting(`${PREFIX[use]}instance`);
  return items && pickProvider(items, own || assistant);
}

/** Puts a fresh provider view (from a test or key change) into every cached providers list. */
export function putProvider(qc: QueryClient, p: AIProvider) {
  qc.setQueriesData<AIProviders>({ queryKey: [...aiKeys.all, "providers"] }, (d) => d && { ...d, items: d.items.map((x) => (x.id === p.id ? p : x)) });
}

/**
 * The provider's last test. Runs on its own every ui.ai.health_interval (0: only
 * when you press Test) while the tab is visible; `ready` staggers the first runs,
 * one provider after the other, so opening the page doesn't fire them all at once.
 */
export function useHealth(p: AIProvider, ready: boolean) {
  const qc = useQueryClient();
  const interval = useSetting("ui.ai.health_interval");
  const auto = interval > 0 && p.enabled && !p.testWakes;
  const q = useQuery<AITestResult>({
    queryKey: aiKeys.health(p.id),
    queryFn: () => aiApi.test(p.id),
    enabled: ready && auto,
    refetchInterval: auto ? interval : false,
    staleTime: auto ? interval : Infinity,
    retry: false,
    meta: { asks: true }, // the answer is the failure too
  });
  useEffect(() => {
    if (q.data) putProvider(qc, q.data.provider);
  }, [q.data, qc]);
  return q;
}
