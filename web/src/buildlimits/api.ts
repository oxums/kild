// What one build may use at a scope, after the server's bound and the machine's
// size (GET /v1/build/limits, core/api/build_limits.go, D393). Mock (?mock=1):
// src/mock/buildLimits.ts.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect } from "react";
import { bootMode } from "@/app/boot";
import { get } from "@/envs/api";
import { useResolvedSetting } from "@/settings/store";
import { chainOf, LIMIT_CPU, LIMIT_MAX_CPU, LIMIT_MAX_MEMORY, LIMIT_MEMORY, type BuildLimits } from "./logic";

type Chain = ReturnType<typeof chainOf>;

async function fetchLimits(chain: Chain): Promise<BuildLimits> {
  if (bootMode() === "mock") return (await import("@/mock/buildLimits")).mockBuildLimits();
  return get<BuildLimits>(`/v1/build/limits?${new URLSearchParams(chain as Record<string, string>)}`);
}

export function useBuildLimits(chain: Chain, enabled = true) {
  return useQuery({ queryKey: ["build-limits", chain], queryFn: () => fetchLimits(chain), enabled, staleTime: 10_000, placeholderData: (p) => p });
}

/** Asks again after every change of a limit: once one is saved, its entry in the store is a new one. */
export function useLimitsFollowSettings() {
  const qc = useQueryClient();
  const cpu = useResolvedSetting(LIMIT_CPU);
  const memory = useResolvedSetting(LIMIT_MEMORY);
  const maxCpu = useResolvedSetting(LIMIT_MAX_CPU);
  const maxMemory = useResolvedSetting(LIMIT_MAX_MEMORY);
  const isolation = useResolvedSetting("builder.isolation");
  useEffect(() => {
    void qc.invalidateQueries({ queryKey: ["build-limits"] });
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- the entries are the signal
  }, [qc, cpu, memory, maxCpu, maxMemory, isolation]);
}
