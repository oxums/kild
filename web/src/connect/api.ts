// kild connect REST seam (core/api/ops_connect.go, D211, D263 to D266). Same
// transport as envs and access: session cookie, problems as ApiError with the
// server's what / why / fix. Live: connect.updated on env.<id> after every
// change and heartbeat; useConnect turns it into a query invalidation. Mock
// (?mock=1): src/mock/connect.ts, loaded on first use.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { bootMode } from "@/app/boot";
import { enc, get, send } from "@/envs/api";
import { useTopic } from "@/live/LiveProvider";
import { useResolvedSetting, useSettingDef } from "@/settings/store";
import { HEARTBEAT_DEFAULT_MS, SETTING_HEARTBEAT } from "./logic";
import type { ConnectInfo } from "./types";

export const connectKey = (envId: string) => ["connect", envId] as const;

const live = {
  info: async (envId: string): Promise<ConnectInfo> => {
    const i = await get<ConnectInfo>(`/v1/environments/${enc(envId)}/connect`);
    return { ...i, devices: i.devices ?? [] };
  },
  revoke: (peerId: string) => send<void>("DELETE", `/v1/connect/peers/${enc(peerId)}?confirm=true`),
};

let mock: Promise<typeof live> | null = null;
const backend = (): Promise<typeof live> => (bootMode() === "mock" ? (mock ??= import("@/mock/connect").then((m) => m.mockConnect())) : Promise.resolve(live));

export const connectApi: typeof live = {
  info: async (envId) => (await backend()).info(envId),
  revoke: async (peerId) => (await backend()).revoke(peerId),
};

/** The environment's connect state, refreshed by connect.updated. */
export function useConnect(envId: string) {
  const qc = useQueryClient();
  // cancelRefetch false: a burst of heartbeats sends one request, not one each.
  useTopic(envId ? `env.${envId}` : null, (ev) => {
    if (ev.kind === "connect.updated") void qc.invalidateQueries({ queryKey: connectKey(envId) }, { cancelRefetch: false });
  });
  return useQuery({ queryKey: connectKey(envId), queryFn: () => connectApi.info(envId), enabled: !!envId });
}

/** connect.heartbeat.interval in ms as resolved for the screen's scope; the server default until it loads. */
export function useHeartbeatMs(): number {
  const r = useResolvedSetting(SETTING_HEARTBEAT);
  const def = useSettingDef(SETTING_HEARTBEAT);
  const ms = r?.value !== undefined ? r.value : def?.default;
  return typeof ms === "number" && ms > 0 ? ms : HEARTBEAT_DEFAULT_MS;
}
