// Cache operations shared by buttons, menus and palette actions: dangerous
// ones confirm (typed for anything that empties a cache, GitHub's
// repo-delete pattern), every failure is a what / why / fix toast.
import { queryClient } from "@/app/queryClient";
import { copy, toastProblem } from "@/backups/ops";
import { bytes } from "@/lib/format";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { cache } from "./api";
import { shortDigest } from "./logic";
import { ck, putUpdate } from "./queries";
import type { CacheFreed, CacheProjectUsage, MirrorUpstream, UpdateState } from "./types";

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
export async function pruneImages(unused: number, unusedBytes: number, onStart?: () => void) {
  const ok = await confirm({
    title: `Remove ${unused} unused ${unused === 1 ? "image" : "images"}?`,
    body: `Frees about ${bytes(unusedBytes)}. Images a service or sandbox runs stay. Rolling back to a removed image pulls it again (through the pull-through cache when it has a copy).`,
    confirmLabel: "Prune unused",
    danger: true,
  });
  if (!ok) return;
  onStart?.();
  try {
    const r = await cache.pruneImages();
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
export async function removeImage(ref: string, size: number, namespace?: string) {
  const ok = await confirm({ title: `Remove ${ref}?`, body: `Frees about ${bytes(size)}. A deploy, rollback or sandbox that needs it pulls it again.`, confirmLabel: "Remove image", danger: true });
  if (!ok) return;
  try {
    await cache.removeImage(ref, namespace);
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
