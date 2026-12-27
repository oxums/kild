// Registry logins REST seam (core/api/ops_registry_logins.go, D372): the
// logins that count for the instance, a workspace or a project, nearest first,
// adding, checking and removing them, Connect GitHub, and the settings from
// before there was a list. Tokens go in and never come out. Live:
// registry.login.updated on config.<scope>[.<id>]. ?mock=1 uses ./mock.ts,
// loaded on first use.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import * as sdk from "@/gen/api/sdk.gen";
import type { EditRegistryLoginInBody, Flow, Imported, Login, OldRegistryLogins, Preset, RegistryLoginFor, RegistryLoginIn, RegistryLoginPlace, RegistryLoginsView, RegistryLoginUse, RegistryLoginView, Result } from "@/gen/api/types.gen";
import { useTopic } from "@/live/LiveProvider";
import { backendOf, o } from "@/traces/http";

export type { EditRegistryLoginInBody as LoginChange, Flow, Imported, Login, OldRegistryLogins, Preset, RegistryLoginFor, RegistryLoginIn, RegistryLoginPlace, RegistryLoginsView, RegistryLoginUse, RegistryLoginView, Result };

/** Where one looks from: a project sees its own, its workspace's and the instance's. */
export interface At {
  projectId?: string;
  workspaceId?: string;
}
export type Place = Pick<RegistryLoginPlace, "scope" | "scopeId">;
export interface Moved {
  added: Login[];
  kept: string[];
  left: OldRegistryLogins[];
}

export interface RegistriesApi {
  list(at: At, q?: { image?: string; uses?: boolean }): Promise<RegistryLoginsView>;
  /** Asks the registry first; refused: ApiError registry_check_failed. */
  add(body: RegistryLoginIn): Promise<{ login?: Login; imported?: Imported }>;
  check(body: RegistryLoginIn): Promise<Result>;
  checkSaved(id: string, image?: string): Promise<Result>;
  edit(id: string, body: EditRegistryLoginInBody): Promise<Login>;
  remove(id: string): Promise<void>;
  /** id: a connected account to sign in again, which stays where it is. */
  connect(at: Place, q: { id?: string; path?: string; image?: string }): Promise<Flow>;
  flow(id: string): Promise<Flow>;
  /** Admins only. */
  old(): Promise<OldRegistryLogins[]>;
  moveOld(): Promise<Moved>;
}

const live: RegistriesApi = {
  list: async (at, q) => (await sdk.listRegistryLogins({ ...o, query: { ...at, image: q?.image || undefined, uses: q?.uses || undefined } })).data,
  add: async (body) => (await sdk.addRegistryLogin({ ...o, body })).data,
  check: async (body) => (await sdk.checkRegistryLogin({ ...o, body })).data,
  checkSaved: async (id, image) => (await sdk.checkSavedRegistryLogin({ ...o, path: { id }, query: { image: image || undefined } })).data,
  edit: async (id, body) => (await sdk.editRegistryLogin({ ...o, path: { id }, body })).data,
  remove: async (id) => void (await sdk.removeRegistryLogin({ ...o, path: { id } })),
  connect: async (at, q) => (await sdk.connectRegistryGithub({ ...o, body: { ...at, id: q.id, path: q.path || undefined, image: q.image || undefined } })).data,
  flow: async (id) => (await sdk.getRegistryGithub({ ...o, path: { id } })).data,
  old: async () => (await sdk.listOldRegistryLogins({ ...o })).data.items,
  moveOld: async () => (await sdk.moveOldRegistryLogins({ ...o })).data,
};

const b = backendOf<RegistriesApi>(live, () => import("./mock").then((m) => m.mockRegistries()));
/** Use this, never `live` or the mock directly. */
export const registriesApi = b.api;
/** Tests: replace the backend. */
export const setRegistriesApi = b.setOverride;

export const registryKey = { all: ["registry-logins"] as const };

export function useRegistryLogins(at: At, q: { image?: string; uses?: boolean } = {}, enabled = true) {
  const qc = useQueryClient();
  const query = useQuery({
    queryKey: [...registryKey.all, at.projectId ?? "", at.workspaceId ?? "", q.image ?? "", !!q.uses],
    queryFn: () => registriesApi.list(at, q),
    enabled,
  });
  const on = (ev: { kind: string }) => {
    if (ev.kind === "registry.login.updated") void qc.invalidateQueries({ queryKey: registryKey.all });
  };
  const topic = (scope: "workspace" | "project") => {
    const id = query.data?.places.find((p) => p.scope === scope)?.scopeId;
    return enabled && id ? `config.${scope}.${id}` : null;
  };
  useTopic(enabled ? "config.instance" : null, on);
  useTopic(topic("workspace"), on);
  useTopic(topic("project"), on);
  return query;
}
