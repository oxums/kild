// Cache operations shared by buttons, menus and palette actions: dangerous
// ones confirm (typed for anything that empties a cache, GitHub's
// repo-delete pattern), every failure is a what / why / fix toast.
import { api } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { copy, toastProblem } from "@/backups/ops";
import { bytes } from "@/lib/format";
import { confirm } from "@/ui/confirm";
import { writeSetting } from "@/settings/screen-write";
import { resolvedSetting } from "@/settings/store";
import { toast } from "@/ui/toast";
import { cache } from "./api";
import { renderSetup, shortDigest, type ToolShell } from "./logic";
import { ck, putUpdate } from "./queries";
import type { CacheFreed, CacheProjectUsage, MirrorUpstream, ToolCachesView, ToolCacheView, ToolId, UpdateState } from "./types";

export { copy };

const refresh = () => queryClient.invalidateQueries({ queryKey: ck.all });

function freedToast(f: CacheFreed, title: string) {
  const errs = f.errors ?? [];
  toast({
    title: f.freedBytes || f.removedEntries ? `${title}: ${bytes(f.freedBytes)} freed` : `${title}: nothing to remove`,
    description: errs.length ? `Some caches failed: ${errs.join("; ")}` : f.removedEntries ? `${f.removedEntries} cache ${f.removedEntries === 1 ? "scope" : "scopes"} removed. The next build of each fills it again.` : "Everything is within the limits.",
    tone: errs.length ? "danger" : "success",
    duration: errs.length ? 10_000 : 4000,
  });
}

/** Applies the project's limits now (what the scheduled prune does). */
export async function pruneProject(p: Pick<CacheProjectUsage, "id" | "name" | "maxBytes">, maxAgeMs: number) {
  const limits = [p.maxBytes > 0 && `keeps at most ${bytes(p.maxBytes)}`, maxAgeMs > 0 && `drops scopes unused for ${Math.round(maxAgeMs / 86_400_000)} days`].filter(Boolean).join(" and ");
  const ok = await confirm({ title: `Prune ${p.name}'s build cache?`, body: `Removes least recently used layers until the project ${limits || "fits its limits"}. Builds that used them run those steps again.`, confirmLabel: "Prune" });
  if (!ok) return;
  try {
    freedToast(await cache.prune({ projectId: p.id }), `Pruned ${p.name}`);
  } catch (err) {
    toastProblem(err, `Couldn't prune ${p.name}'s cache`);
  }
  void refresh();
}

/** Empties a service's cache (or the whole project's with no service). Typed confirm. */
export async function clearCache(projectId: string, name: string, serviceId?: string) {
  const ok = await confirm({
    title: serviceId ? `Clear ${name}'s build cache?` : `Clear every build cache of ${name}?`,
    body: serviceId ? "Every cached layer of this service goes. Its next build runs every step from scratch, which is slower but proves the build doesn't depend on stale layers." : "Every service in the project rebuilds from scratch next time.",
    confirmLabel: "Clear cache",
    danger: true,
    typeToConfirm: name,
  });
  if (!ok) return;
  try {
    freedToast(await cache.purge({ projectId, serviceId, confirm: name }), `Cleared ${name}`);
  } catch (err) {
    toastProblem(err, `Couldn't clear ${name}'s cache`);
  }
  void refresh();
}

export async function pruneMirrors() {
  const ok = await confirm({ title: "Evict expired cached images?", body: "Removes images unused for longer than registry.mirror.ttl, then the least recently used until the cache fits registry.mirror.max_size. Pulls of evicted images go upstream again.", confirmLabel: "Evict" });
  if (!ok) return;
  try {
    const f = await cache.pruneMirrors();
    toast({ title: f.removed ? `Evicted ${f.removed} ${f.removed === 1 ? "image" : "images"}` : "Nothing to evict", description: f.removed ? `${bytes(f.freedBytes)} freed now; layers fetched in the last few minutes go in the next collection.` : "Every cached image is recent and the cache is under its size cap.", tone: "success" });
  } catch (err) {
    toastProblem(err, "Couldn't evict cached images");
  }
  void refresh();
}

export async function purgeMirror(u: Pick<MirrorUpstream, "name" | "images" | "bytes">) {
  const ok = await confirm({
    title: `Empty the ${u.name} cache?`,
    body: `${u.images} cached ${u.images === 1 ? "image" : "images"} (${bytes(u.bytes)}) go. Running services keep working; their next pull fetches from ${u.name} again, which counts against its rate limit.`,
    confirmLabel: "Empty cache",
    danger: true,
    typeToConfirm: u.name,
  });
  if (!ok) return;
  try {
    const f = await cache.purgeMirror(u.name, u.name);
    toast({ title: `Emptied the ${u.name} cache`, description: `${f.removed} ${f.removed === 1 ? "image" : "images"}, ${bytes(f.freedBytes)} freed.`, tone: "success" });
  } catch (err) {
    toastProblem(err, `Couldn't empty the ${u.name} cache`);
  }
  void refresh();
}

/** True when the upstream answered (the Check button morphs to a tick or a cross). */
export async function checkMirror(name: string): Promise<boolean> {
  try {
    const r = await cache.checkMirror(name);
    if (r.reachable) toast({ title: `${name} is reachable`, description: `${r.latencyMs} ms round trip${r.status ? ` (HTTP ${r.status}${r.status === 401 ? ", asks for a token as expected" : ""})` : ""}.`, tone: "success", duration: 3000 });
    else toast({ title: `Can't reach ${name}`, description: `${r.error ?? "No answer."} Cached images are still served${r.error?.includes("timeout") ? "; raise registry.mirror.upstream_timeout if the link is slow" : ""}. Check this host's internet access and DNS (curl -I of the upstream URL).`, tone: "danger", duration: 10_000 });
    return r.reachable;
  } catch (err) {
    toastProblem(err, `Couldn't check ${name}`);
    return false;
  }
}

/** Removes every image nothing uses (keeps ones pulled within cache.images.prune_min_age). `onStart` runs once confirmed; progress arrives as images.prune events. */
export async function pruneImages(unused: number, unusedBytes: number, onStart?: () => void, node?: { id: string; name: string }) {
  const ok = await confirm({
    title: `Remove ${unused} unused ${unused === 1 ? "image" : "images"}${node ? ` from ${node.name}` : ""}?`,
    body: `Frees about ${bytes(unusedBytes)}. Images a service or sandbox runs stay. Rolling back to a removed image pulls it again (through the pull-through cache when it has a copy).`,
    confirmLabel: "Prune unused",
    danger: true,
  });
  if (!ok) return;
  onStart?.();
  try {
    const r = await cache.pruneImages(node?.id);
    toast({
      title: r.removed.length ? `Removed ${r.removed.length} ${r.removed.length === 1 ? "image" : "images"}` : "Nothing to remove",
      description: r.removed.length ? `About ${bytes(r.reclaimedBytes)} freed.` : "Every unused image was pulled in the last few moments (cache.images.prune_min_age); try again shortly.",
      tone: "success",
    });
  } catch (err) {
    toastProblem(err, "Couldn't prune the images");
  }
  void refresh();
}

/** Removes one image nothing uses (`namespace`: a sandbox image's, as listed). */
export async function removeImage(ref: string, size: number, namespace?: string, node?: string) {
  const ok = await confirm({ title: `Remove ${ref}?`, body: `Frees about ${bytes(size)}. A deploy, rollback or sandbox that needs it pulls it again.`, confirmLabel: "Remove image", danger: true });
  if (!ok) return;
  try {
    await cache.removeImage(ref, namespace, node);
    toast({ title: "Image removed", description: `${ref} · ${bytes(size)} freed.`, tone: "success" });
  } catch (err) {
    toastProblem(err, `Couldn't remove ${ref}`);
  }
  void refresh();
}

export async function copyHosts(upstream?: string) {
  try {
    const hs = await queryClient.fetchQuery({ queryKey: ck.hosts, queryFn: () => cache.mirrorHosts() });
    const h = upstream ? hs.filter((x) => x.upstream === upstream) : hs;
    if (!h.length) return toast({ title: "Nothing to copy", description: "No upstream is enabled. Turn one on in registry.mirror.upstreams.", tone: "danger" });
    await copy(h.map((x) => `# /etc/containerd/certs.d/${x.upstream}/hosts.toml\n${x.hostsToml}`).join("\n"), upstream ? `${upstream} hosts.toml` : "hosts.toml files");
  } catch (err) {
    toastProblem(err, "Couldn't load the mirror config");
  }
}

// ---- tool caches ----

/** Turns one tool's cache on or off for a project; the switch moves at once and goes back if the server says no. */
export async function toggleTool(projectId: string, t: Pick<ToolCacheView, "id" | "name">, enabled: boolean) {
  const key = ck.tools(projectId);
  await queryClient.cancelQueries({ queryKey: key });
  const before = queryClient.getQueryData<ToolCachesView>(key);
  queryClient.setQueryData<ToolCachesView>(key, (v) => v && { ...v, tools: (v.tools ?? []).map((x) => (x.id === t.id ? { ...x, enabled } : x)) });
  try {
    queryClient.setQueryData(key, await cache.setToolCache(projectId, t.id, enabled));
    toast({ title: `${t.name} cache ${enabled ? "on" : "off"}`, description: enabled ? "The next builds read and fill it." : "Builds do without it. What is kept stays until it is pruned.", tone: "success", duration: 2500 });
  } catch (err) {
    queryClient.setQueryData(key, before);
    toastProblem(err, `Couldn't turn ${t.name}'s cache ${enabled ? "on" : "off"}`);
  }
}

export const SHARE = "cache.share_projects";

/** One tool cache for the workspace's projects, or this project's own. "": the whole server. Nothing is deleted. */
export async function setSharing(projectId: string, on: boolean) {
  let ok = true;
  if (projectId) {
    // Not writeSetting: it would show the project's value as the server's (settings/store.ts keeps one per key).
    const ref = { scope: "project", id: projectId } as const;
    queryClient.setQueryData<ToolCachesView>(ck.tools(projectId), (v) => v && { ...v, sharing: on, sharingOff: on ? undefined : "project" });
    try {
      await (on ? api.resetSetting(SHARE, ref) : api.setSetting(SHARE, false, ref));
    } catch (err) {
      ok = false;
      toastProblem(err, `Couldn't ${on ? "share" : "stop sharing"} this project's tool caches`);
    }
  } else ok = await writeSetting(SHARE, on, resolvedSetting(SHARE), { scope: "instance" });
  if (ok) toast({ title: on ? "Tool caches are shared" : "Tool caches are not shared", description: on ? "The next builds read what the workspace's other projects cached." : "What is shared stays for the others. The next builds fill a cache of their own.", tone: "success", duration: 3500 });
  await queryClient.invalidateQueries({ queryKey: ["cache", "tools"] });
}

/** Empties what the workspace's projects share of one tool. */
export async function clearShared(projectId: string, t: Pick<ToolCacheView, "id" | "name" | "sharedBytes">) {
  const ok = await confirm({
    title: `Clear ${t.name}'s shared cache?`,
    body: `${bytes(t.sharedBytes)} go, for every project of the workspace. Their next ${t.name} runs do the work again and fill it.`,
    confirmLabel: "Clear for all projects",
    danger: true,
    typeToConfirm: t.id,
  });
  if (!ok) return;
  try {
    freedToast(await cache.clearToolCache(projectId, t.id, t.id, true), `Cleared ${t.name}`);
  } catch (err) {
    toastProblem(err, `Couldn't clear ${t.name}'s shared cache`);
  }
  void refresh();
}

/** Empties one tool's cache in a project (every scope). Typed confirm: the tool's id. */
export async function clearTool(projectId: string, projectName: string, t: Pick<ToolCacheView, "id" | "name" | "bytes" | "entries">) {
  const ok = await confirm({
    title: `Clear ${t.name}'s cache in ${projectName}?`,
    body: `${t.entries} ${t.entries === 1 ? "entry" : "entries"} (${bytes(t.bytes)}) go, from this project's builds, pull requests and people. The next ${t.name} runs do the work again and fill it.`,
    confirmLabel: "Clear cache",
    danger: true,
    typeToConfirm: t.id,
  });
  if (!ok) return;
  try {
    freedToast(await cache.clearToolCache(projectId, t.id, t.id), `Cleared ${t.name}`);
  } catch (err) {
    toastProblem(err, `Couldn't clear ${t.name}'s cache`);
  }
  void refresh();
}

/** Copies a tool's settings (with a fresh token) for a shell. The token is a secret: the toast never shows it. */
export async function copyToolSettings(projectId: string, tool: ToolId, name: string, shell: ToolShell) {
  try {
    const tok = await queryClient.fetchQuery({ queryKey: ck.toolToken(projectId, tool, false), queryFn: () => cache.toolToken({ projectId, tools: [tool] }), staleTime: Infinity });
    const st = tok.setups?.find((x) => x.tool === tool);
    if (!st) return toast({ title: `No settings for ${name}`, description: "The server didn't return this tool's settings. Update the server and reload the page.", tone: "danger" });
    await navigator.clipboard.writeText(renderSetup(st, tok, shell, projectId));
    toast({ title: `Copied ${name} settings`, description: `With a token valid until ${new Date(tok.expiresAt).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}. Keep it out of your repository.`, tone: "success", duration: 3000 });
  } catch (err) {
    if (err instanceof DOMException) return toast({ title: `Couldn't copy ${name} settings`, description: "The browser blocked clipboard access. Allow it for this site, or open Use outside Kild and select the text.", tone: "danger" });
    toastProblem(err, `Couldn't get ${name} settings`);
  }
}

// ---- image updates ----

export async function checkUpdate(resourceId: string, name: string) {
  try {
    const u = await cache.checkUpdate(resourceId);
    putUpdate(queryClient, u);
    if (u.status === "error") toast({ title: `Couldn't check ${name}`, description: u.error, tone: "danger", duration: 10_000 });
    else if (u.latest && u.latest !== u.current) toast({ title: `New image for ${name}`, description: `${u.image} now points to ${shortDigest(u.latest)}.${u.mode === "auto" ? " Deploying it." : ""}`, tone: "success", action: u.mode === "auto" ? undefined : { label: "Deploy", onClick: () => void applyUpdate(u) } });
    else toast({ title: `${name} is up to date`, description: `${u.image} still points to ${shortDigest(u.current)}.`, tone: "success", duration: 3000 });
  } catch (err) {
    toastProblem(err, `Couldn't check ${name} for an update`);
  }
}

export async function applyUpdate(u: Pick<UpdateState, "resourceId" | "name" | "latest">) {
  try {
    putUpdate(queryClient, await cache.applyUpdate(u.resourceId));
    toast({ title: `Deploying ${u.name}`, description: `Pinned to ${shortDigest(u.latest)}. If it crashes while being watched it rolls back on its own.`, tone: "success" });
  } catch (err) {
    toastProblem(err, `Couldn't deploy ${u.name}'s update`);
  }
}

export async function skipUpdate(u: Pick<UpdateState, "resourceId" | "name" | "latest">) {
  const ok = await confirm({ title: `Skip ${shortDigest(u.latest)}?`, body: `${u.name} won't update to this image automatically. A newer push to the tag is offered again; Deploy still works by hand.`, confirmLabel: "Skip" });
  if (!ok) return;
  try {
    putUpdate(queryClient, await cache.skipUpdate(u.resourceId, u.latest));
  } catch (err) {
    toastProblem(err, `Couldn't skip ${u.name}'s update`);
  }
}
