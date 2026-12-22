// The dev boxes REST seam (core/api/ops_devboxes.go, D212, D291-D294): a
// project's dev boxes with your quotas, one with its setup log, create,
// start, stop, rebuild, delete (?confirm=true), and prebuilds. Live changes
// arrive as devbox.updated / devbox.deleted and devbox.prebuild.updated /
// devbox.prebuilds.updated on project.<id>. ?mock=1 uses ./mock.ts, loaded
// on first use.
import * as sdk from "@/gen/api/sdk.gen";
import type { Devbox, DevboxCreate, DevboxGitPush, DevboxLimits, DevboxList, DevboxPort, DevboxPrebuilds, DevboxView, Devcontainer, GitCredential, GitCredentialSet, Prebuild, PrebuildConfig, PrebuildTarget } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";

export type { Devbox, DevboxCreate, DevboxGitPush, DevboxLimits, DevboxList, DevboxPort, DevboxPrebuilds, DevboxView, Devcontainer, GitCredential, GitCredentialSet, Prebuild, PrebuildConfig, PrebuildTarget };

export interface DevboxesApi {
  /** owner "me": only yours. The limits always count yours. */
  list(projectId: string, owner?: "me" | "all"): Promise<DevboxList>;
  get(id: string): Promise<DevboxView>;
  /** Answers at once with state "creating"; the rest arrives as devbox.updated. */
  create(projectId: string, body: DevboxCreate): Promise<Devbox>;
  /**
   * Deletes it, its sandbox and its volume (sends confirm=true). force: forget it
   * even when those cannot be deleted (after a delete answered delete_failed).
   */
  remove(id: string, force?: boolean): Promise<void>;
  start(id: string): Promise<Devbox>;
  stop(id: string): Promise<Devbox>;
  rebuild(id: string): Promise<Devbox>;
  prebuilds(projectId: string): Promise<DevboxPrebuilds>;
  setPrebuilds(projectId: string, body: PrebuildConfig): Promise<PrebuildConfig>;
  runPrebuild(projectId: string, target: PrebuildTarget): Promise<Prebuild>;
  prebuild(id: string): Promise<Prebuild>;
  /** Your own git credentials (D306), by host, never the tokens. */
  gitCredentials(): Promise<GitCredential[]>;
  /** Adds or replaces the one for body.host. */
  setGitCredential(body: GitCredentialSet): Promise<GitCredential>;
  removeGitCredential(host: string): Promise<void>;
}

const live: DevboxesApi = {
  list: async (projectId, owner = "all") => {
    const d = (await sdk.listDevboxes({ ...o, path: { id: projectId }, query: { owner } })).data;
    return { ...d, items: arr(d.items) };
  },
  get: async (id) => {
    const v = (await sdk.getDevbox({ ...o, path: { id } })).data;
    return { ...v, log: arr(v.log) };
  },
  create: async (projectId, body) => (await sdk.createDevbox({ ...o, path: { id: projectId }, body })).data,
  remove: async (id, force) => {
    const query = { confirm: "true", force: force || undefined };
    await sdk.deleteDevbox({ ...o, path: { id }, query });
  },
  start: async (id) => (await sdk.startDevbox({ ...o, path: { id } })).data,
  stop: async (id) => (await sdk.stopDevbox({ ...o, path: { id } })).data,
  rebuild: async (id) => (await sdk.rebuildDevbox({ ...o, path: { id } })).data,
  prebuilds: async (projectId) => {
    const d = (await sdk.listDevboxPrebuilds({ ...o, path: { id: projectId } })).data;
    return { ...d, items: arr(d.items), settings: { ...d.settings, targets: arr(d.settings?.targets) } };
  },
  setPrebuilds: async (projectId, body) => (await sdk.setDevboxPrebuilds({ ...o, path: { id: projectId }, body })).data,
  runPrebuild: async (projectId, body) => (await sdk.runDevboxPrebuild({ ...o, path: { id: projectId }, body })).data,
  prebuild: async (id) => (await sdk.getDevboxPrebuild({ ...o, path: { id } })).data,
  gitCredentials: async () => arr((await sdk.listGitCredentials({ ...o })).data.items),
  setGitCredential: async (body) => (await sdk.setGitCredential({ ...o, body })).data,
  removeGitCredential: async (host) => void (await sdk.deleteGitCredential({ ...o, path: { host } })),
};

const b = backendOf<DevboxesApi>(live, () => import("./mock").then((m) => m.mockDevboxes()));
/** Use this, never `live` or the mock directly. */
export const devboxesApi = b.api;
/** Tests: replace the backend. */
export const setDevboxesApi = b.setOverride;
