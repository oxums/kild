// Access policies and share links REST seam (core/api/ops_access.go,
// ops_share.go, D199). Same transport as scan and envs: session cookie,
// Idempotency-Key on POST, problems as ApiError with the server's what / why /
// fix. Types come from the generated client (web/src/gen/api). Live:
// access.updated (subject: service id) and share.updated (subject: link id)
// on env.<id>, access.default.updated on instance, workspace.<id> and
// project.<id>; useAccessLive and useDefaultsLive turn them into query
// invalidations.
import { useQueryClient } from "@tanstack/react-query";
import { enc, get, send } from "@/envs/api";
import type { AccessDefaults, AccessDefaultScope, AccessPolicy, AccessReady, AccessView, ProjectDflt, ShareCreate, ShareView, TokenCreated, TokenEntry } from "@/gen/api/types.gen";
import { useTopic } from "@/live/LiveProvider";
import { useResolvedSetting, useSettingDef } from "@/settings/store";
import { tcpKey } from "@/tcphttp/api";
import { parseDurations, presetsOf, type Preset, type ScopeAt } from "./logic";

export type { AccessDefaults, AccessDefaultScope, AccessPolicy, AccessReady, AccessView, ProjectDflt, ShareCreate, ShareView, TokenCreated, TokenEntry };

export const accessKey = {
  all: ["access"] as const,
  view: (resourceId: string) => ["access", "view", resourceId] as const,
  defaults: (only: ScopeAt | undefined) => ["access", "defaults", only?.kind ?? "", only?.id ?? ""] as const,
  /** Every link of the environment: one query feeds the env list and each service's. */
  shares: (envId: string) => ["shares", envId] as const,
};

const dflt = (at: ScopeAt) => `/v1/${at.kind === "instance" ? "instance" : `${at.kind}s/${enc(at.id)}`}/access-default?confirm=true`;
const res = (id: string) => `/v1/resources/${enc(id)}/access`;

export const accessApi = {
  view: (id: string) => get<AccessView>(res(id)),
  setPassword: (id: string, password: string) => send<AccessView>("PUT", `${res(id)}/password`, { password }),
  removePassword: (id: string) => send<AccessView>("DELETE", `${res(id)}/password?confirm=true`),
  signOutAll: (id: string) => send<AccessView>("POST", `/v1/services/${enc(id)}/access/sign-out-all?confirm=true`, {}),
  createToken: (id: string, name: string) => send<TokenCreated>("POST", `${res(id)}/tokens`, { name }),
  deleteToken: (id: string, tokenId: string) => send<AccessView>("DELETE", `${res(id)}/tokens/${enc(tokenId)}?confirm=true`),
  /** The scopes that can set a default, a page of projects at a time; only: one workspace or project with the scopes above it. */
  defaults: (only: ScopeAt | undefined, after: string) =>
    get<AccessDefaults>(`/v1/access-defaults?limit=500&after=${enc(after)}${only && only.kind !== "instance" ? `&${only.kind}Id=${enc(only.id)}` : ""}`),
  /** Both ask first in the UI (settings' DefaultsCard), so they confirm. */
  setDefault: (at: ScopeAt, d: ProjectDflt) => send<ProjectDflt>("PUT", dflt(at), d),
  removeDefault: (at: ScopeAt) => send<ProjectDflt>("DELETE", dflt(at)),
  shares: async (envId: string) => (await get<ShareView[] | null>(`/v1/environments/${enc(envId)}/shares`)) ?? [],
  share: (resourceId: string, body: ShareCreate) => send<ShareView>("POST", `/v1/resources/${enc(resourceId)}/shares`, body),
  extend: (id: string, bySeconds: number, ifVersion: number) => send<ShareView>("POST", `/v1/shares/${enc(id)}/extend`, { bySeconds, ifVersion }),
  revoke: (id: string, ifVersion: number) => send<void>("DELETE", `/v1/shares/${enc(id)}?confirm=true&ifVersion=${ifVersion}`),
};

/**
 * A server duration setting (share.max_lifetime, access.session.max_age) in
 * seconds, as resolved for this user; the fallback until the defs arrive.
 */
export function useDurationSetting(key: string, fallbackSeconds: number): number {
  const r = useResolvedSetting(key);
  const def = useSettingDef(key);
  const ms = r?.value !== undefined ? r.value : def?.default;
  return typeof ms === "number" && ms > 0 ? ms / 1000 : fallbackSeconds;
}

/** A preset list setting (ui.share.lifetime_presets, ui.access.session_presets), parsed; its fallback until the defs arrive or when nothing in it is valid. */
export function usePresetSetting(key: "ui.share.lifetime_presets" | "ui.access.session_presets", fallback: string, zero = false): Preset[] {
  const r = useResolvedSetting(key);
  const def = useSettingDef(key);
  const text = r?.value !== undefined ? r.value : def?.default;
  return presetsOf(parseDurations(typeof text === "string" ? text : fallback, fallback, zero));
}

/** Refreshes everything access when a default changes at one of these scopes. */
export function useDefaultsLive(projectId?: string, workspaceId?: string) {
  const qc = useQueryClient();
  const on = (ev: { kind: string }) => {
    if (ev.kind !== "access.default.updated") return;
    void qc.invalidateQueries({ queryKey: accessKey.all }, { cancelRefetch: false });
    void qc.invalidateQueries({ queryKey: tcpKey.lists }, { cancelRefetch: false }); // their signIn follows it
  };
  useTopic("instance", on);
  useTopic(workspaceId ? `workspace.${workspaceId}` : null, on);
  useTopic(projectId ? `project.${projectId}` : null, on);
}

/** Refreshes access views and share lists from the environment's live events. */
export function useAccessLive(envId: string | undefined) {
  const qc = useQueryClient();
  // cancelRefetch false: several mounted lists hear the same event, one request goes out.
  useTopic(envId ? `env.${envId}` : null, (ev) => {
    if (ev.kind === "access.updated") void qc.invalidateQueries({ queryKey: accessKey.view(ev.id) }, { cancelRefetch: false });
    else if (ev.kind === "share.updated" && envId) void qc.invalidateQueries({ queryKey: accessKey.shares(envId) }, { cancelRefetch: false });
  });
}
