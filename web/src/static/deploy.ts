// Uploads in this tab, per site: progress for the Deployments tab's upload
// row, a toast with what happened, Retry (resumes) and Cancel. A site that is
// only staged has nowhere to receive files yet, so its folder waits here and
// goes up right after the changes apply (panel/ops applyStaged calls
// flushStaticUploads), like panel/upload does for services.
import { useSyncExternalStore } from "react";
import { ApiError } from "@/api/api";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { bytes } from "@/lib/format";
import { alwaysIgnored, pickFolder, type Folder } from "@/panel/upload";
import { errorText } from "@/panel/ops";
import { openDeployment } from "@/panel/panel-store";
import { toast } from "@/ui/toast";
import { staticApi, staticKey } from "./api";
import { filesLabel, suggestRoot } from "./logic";
import { staticSetting } from "./settings";
import { reroot, runUpload, siteFiles, type LocalFile, type Progress } from "./upload";

export interface SiteUpload {
  siteId: string;
  siteName: string;
  folder: string;
  files: LocalFile[];
  progress: Progress;
  error?: string;
  startedAt: number;
  abort: AbortController;
}

let uploads: ReadonlyMap<string, SiteUpload> = new Map();
const listeners = new Set<() => void>();
const set = (id: string, u: SiteUpload | null) => {
  const next = new Map(uploads);
  if (u) next.set(id, u);
  else next.delete(id);
  uploads = next;
  listeners.forEach((f) => f());
};
const subscribe = (f: () => void) => (listeners.add(f), () => void listeners.delete(f));

/** The site's upload in this tab, if one is running or stopped with an error. */
export function useSiteUpload(siteId: string): SiteUpload | undefined {
  return useSyncExternalStore(subscribe, () => uploads.get(siteId));
}

export const siteUpload = (siteId: string) => uploads.get(siteId);

const toastId = (siteId: string) => `static-upload-${siteId}`;

/** Deploys files to a site; resolves when committed (the deployment then goes live on its own). */
export async function deployFiles(site: { id: string; name: string }, folder: string, files: LocalFile[]): Promise<void> {
  const running = uploads.get(site.id);
  if (running && !running.error) {
    toast({ title: `${site.name} is uploading already`, description: `Wait for ${running.folder} to finish, or cancel it on the site's Deployments tab.`, tone: "info" });
    return;
  }
  if (!files.length) {
    toast({ title: `Nothing to deploy in ${folder}`, description: `It is empty, or holds only ${alwaysIgnored().join(", ")} (left out of every upload; Settings › Uploads). Pick the folder your build writes, like dist.`, tone: "danger" });
    return;
  }
  // People drop the project, not its output: deploy dist/ (or build/, out/…) when only it has an index.html.
  const sub = suggestRoot(files.map((f) => f.path));
  let label = folder;
  if (sub) {
    files = reroot(files, sub);
    label = `${folder}/${sub}`;
    toast({ title: `Deploying ${label}`, description: `${folder} has no index.html at its top, ${sub} does, so that is the site.`, tone: "info", duration: 4000 });
  }
  const abort = new AbortController();
  const u: SiteUpload = { siteId: site.id, siteName: site.name, folder: label, files, startedAt: Date.now(), abort, progress: { phase: "hashing", done: 0, total: files.length, bytesSent: 0, bytesTotal: 0, reused: 0 } };
  set(site.id, u);
  try {
    const out = await runUpload(staticApi, site.id, files, {
      concurrency: staticSetting("ui.static.upload.concurrency"),
      hashConcurrency: staticSetting("ui.static.hash.concurrency"),
      retries: staticSetting("ui.static.upload.retries"),
      backoff: staticSetting("ui.static.upload.backoff"),
      backoffMax: staticSetting("ui.static.upload.backoff_max"),
      message: `Upload of ${label}`,
      signal: abort.signal,
      storage: sessionStorage,
      onProgress: (progress) => {
        const cur = uploads.get(site.id);
        if (cur?.abort === abort) set(site.id, { ...cur, progress });
      },
    });
    set(site.id, null);
    void queryClient.invalidateQueries({ queryKey: staticKey.all(site.id) });
    void queryClient.invalidateQueries({ queryKey: qk.deployments(site.id) });
    const left = out.warnings?.length ?? 0;
    toast({
      id: toastId(site.id),
      title: `${label} is going live on ${site.name}`,
      description: `${filesLabel(files.length)}, ${bytes(files.reduce((n, f) => n + f.file.size, 0))}.${left ? ` ${left} left out: ${out.warnings!.map((w) => w.text).join(" ")}` : ""}`,
      tone: left ? "info" : "success",
      action: { label: "Logs", onClick: () => openDeployment(site.id, out.deployment.id, "build") },
    });
  } catch (e) {
    if (e instanceof DOMException && e.name === "AbortError") {
      set(site.id, null);
      toast({ id: toastId(site.id), title: `Stopped uploading ${label}`, description: "Nothing changed on the site. Drop the folder again to resume: files already sent are not sent twice." });
      return;
    }
    const why = uploadError(e);
    const cur = uploads.get(site.id);
    if (cur?.abort === abort) set(site.id, { ...cur, error: why, progress: { ...cur.progress, phase: "failed" } });
    toast({ id: toastId(site.id), title: `Couldn't deploy ${label} to ${site.name}`, description: why, tone: "danger", duration: 12_000, action: { label: "Retry", onClick: () => void retryUpload(site.id) } });
  }
}

/** An upload failure in plain words, with what to do. */
export function uploadError(e: unknown): string {
  if (e instanceof ApiError && e.status === 0) return `${errorText(e)} Kild retried ${staticSetting("ui.static.upload.retries")} times (ui.static.upload.retries). Retry resumes: files already sent stay on the server.`;
  return errorText(e);
}

/** Tries a stopped upload again: the server is asked what it still lacks first. */
export async function retryUpload(siteId: string) {
  const u = uploads.get(siteId);
  if (!u) return;
  set(siteId, null);
  await deployFiles({ id: u.siteId, name: u.siteName }, u.folder, u.files);
}

export function cancelUpload(siteId: string) {
  const u = uploads.get(siteId);
  if (!u) return;
  if (u.error) set(siteId, null);
  else u.abort.abort();
}

/** Asks for a folder (or takes the one given) and deploys it to the site: now when it exists, after the next deploy when it is only staged. */
export async function deployFolderToSite(envId: string, site: { id: string; name: string }, given?: Folder | null) {
  const folder = given ?? (await pickFolder());
  if (!folder) return;
  const files = siteFiles(folder.files, alwaysIgnored());
  const view = queryClient.getQueryData<EnvironmentView>(qk.env(envId));
  if (view?.changeset?.changes.some((c) => c.resourceId === site.id && c.op === "create")) {
    queueStaticUpload(envId, site.id, folder);
    toast({ title: `${folder.name} goes up when you deploy`, description: `${filesLabel(files.length)}, ${bytes(files.reduce((n, f) => n + f.file.size, 0))}. ${site.name} is still staged, so it has nowhere to receive them yet.` });
    return;
  }
  await deployFiles(site, folder.name, files);
}

// ---- folders waiting for their staged site ----

const pending = new Map<string, { envId: string; folder: Folder }>();

// shortcut: kept in memory only, so a reload before deploying drops the folder (the site stays staged, empty); persist in IndexedDB if that bites.
export function queueStaticUpload(envId: string, siteId: string, folder: Folder) {
  pending.set(siteId, { envId, folder });
}

export const pendingStaticUpload = (siteId: string) => pending.get(siteId)?.folder;

/** After the changes applied and deployed: every staged site exists now (`only`: of these), so its waiting folder goes up. */
export function flushStaticUploads(envId: string, only?: string[]) {
  const view = queryClient.getQueryData<EnvironmentView>(qk.env(envId));
  for (const [id, p] of pending) {
    if (p.envId !== envId || (only && !only.includes(id))) continue;
    pending.delete(id);
    const r = view?.resources.find((x) => x.id === id);
    if (r) void deployFiles({ id, name: r.name }, p.folder.name, siteFiles(p.folder.files, alwaysIgnored()));
  }
}
