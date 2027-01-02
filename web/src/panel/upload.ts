// Deploying a folder from the browser, as `kild up` does from a terminal: pick
// (or drop) a folder, leave out what .gitignore/.kildignore say, pack it into a
// .tar.gz and POST it to /v1/resources/{id}/upload. A service that is only
// staged has nowhere to upload to yet, so its folder waits here and goes up
// right after the changes apply (applyStaged calls flushPendingUploads).
import { api } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { bytes } from "@/lib/format";
import { fromInput, packTarGz, selectFiles, type PackFile } from "@/lib/pack";
import { getSetting } from "@/settings/store";
import { toast } from "@/ui/toast";
import { errorText } from "./ops";
import { openDeployment } from "./panel-store";

export interface Folder {
  name: string;
  files: PackFile[];
  /** Files the ignore rules already left out (set once they were applied). */
  skipped?: number;
}

export const alwaysIgnored = () =>
  getSetting("ui.upload.always_ignore")
    .split(",")
    .map((s) => s.trim())
    .filter(Boolean);

/** Opens the system folder picker; null when cancelled. Call it from a click (browsers need the user gesture). */
export function pickFolder(): Promise<Folder | null> {
  return new Promise((done) => {
    const input = document.createElement("input");
    input.type = "file";
    input.webkitdirectory = true;
    input.addEventListener("change", () => done(input.files?.length ? fromInput(input.files) : null), { once: true });
    input.addEventListener("cancel", () => done(null), { once: true });
    input.click();
  });
}

/** Ignore rules applied: what would go up. */
export async function prepare(folder: Folder) {
  const { kept, skipped } = await selectFiles(folder.files, alwaysIgnored());
  return { kept, skipped, size: kept.reduce((n, f) => n + f.file.size, 0) };
}

/** Packs and uploads a folder to an applied service; a toast follows it and opens the deployment. */
export async function uploadFolder(resourceId: string, folder: Folder, serviceName = "the service") {
  const run = async () => {
    const { kept } = await prepare(folder);
    if (!kept.length)
      throw new Error(`Every file in ${folder.name} is ignored (.gitignore, .kildignore, or ${alwaysIgnored().join(", ")} in Settings → Uploads). Pick another folder, or loosen the ignore rules.`);
    const archive = await packTarGz(kept);
    const d = await api.uploadSource(resourceId, archive, `Uploaded ${folder.name} (${kept.length} file${kept.length === 1 ? "" : "s"}, ${bytes(archive.size)})`);
    void queryClient.invalidateQueries({ queryKey: qk.deployments(resourceId) });
    return d;
  };
  return toast.promise(run(), {
    loading: `Uploading ${folder.name} to ${serviceName}…`,
    success: (d) => ({ title: `${folder.name} is deploying to ${serviceName}`, action: { label: "View", onClick: () => openDeployment(resourceId, d.id, "build") } }),
    error: (e) => ({ title: `Couldn't upload ${folder.name}`, description: errorText(e) }),
  });
}

// ---- folders waiting for their staged service ----

const pending = new Map<string, { envId: string; folder: Folder }>();

// shortcut: kept in memory only, so a reload before deploying drops the folder (the service stays staged, empty); persist in IndexedDB if that bites.
export function queueUpload(envId: string, resourceId: string, folder: Folder) {
  pending.set(resourceId, { envId, folder });
}

export const pendingUpload = (resourceId: string) => pending.get(resourceId)?.folder;

/** After the changes applied and deployed: every staged service exists now (`only`: of these), so its waiting folder goes up. */
export function flushPendingUploads(envId: string, only?: string[]) {
  const view = queryClient.getQueryData<EnvironmentView>(qk.env(envId));
  for (const [rid, p] of pending) {
    if (p.envId !== envId || (only && !only.includes(rid))) continue;
    pending.delete(rid);
    // Not there: its creation was discarded before deploying.
    const r = view?.resources.find((x) => x.id === rid);
    if (r) void uploadFolder(rid, p.folder, r.name).catch(() => {});
  }
}

/** Asks for a folder and deploys it to a service: now when it exists, after the next deploy when it is only staged. */
export async function deployFolderTo(envId: string, resourceId: string, given?: Folder) {
  const folder = given ?? (await pickFolder());
  if (!folder) return;
  const view = queryClient.getQueryData<EnvironmentView>(qk.env(envId));
  const name = view?.resources.find((r) => r.id === resourceId)?.name ?? "the service";
  if (view?.changeset?.changes.some((c) => c.resourceId === resourceId && c.op === "create")) {
    queueUpload(envId, resourceId, folder);
    const { kept, size } = await prepare(folder);
    toast({ title: `${folder.name} goes up when you deploy`, description: `${kept.length} files, ${bytes(size)}. ${name} is still staged, so it has nowhere to receive them yet.` });
    return;
  }
  await uploadFolder(resourceId, folder, name).catch(() => {});
}
