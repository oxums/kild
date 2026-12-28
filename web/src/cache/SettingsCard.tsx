// The Build cache entry on the Settings screen: a glance at cache size, hit
// rate and the pull-through cache, and the way into Settings › Build cache,
// where its rules are changed. The ui.cache.* settings list under it.
import { Link } from "@tanstack/react-router";
import { ChevronRight } from "lucide-react";
import { bytes } from "@/lib/format";
import { buttonVariants } from "@/ui/button";
import { mirrorHitRate } from "./logic";
import { useCacheUsage, useMirrors } from "./queries";

export function CacheSettingsCard() {
  const u = useCacheUsage().data;
  const m = useMirrors().data;
  const ps = u?.projects ?? [];
  const builds = ps.reduce((n, p) => n + p.builds, 0);
  const rate = builds ? ps.reduce((n, p) => n + p.hitRate * p.builds, 0) / builds : 0;
  const ups = m?.upstreams ?? [];
  const mirrored = ups.reduce((n, x) => n + x.bytes, 0);
  const mrate = ups.length ? mirrorHitRate(ups.reduce((a, x) => ({ ...a, hits: a.hits + x.stats.hits, misses: a.misses + x.stats.misses, revalidations: a.revalidations + x.stats.revalidations, stale: a.stale + x.stats.stale }), { hits: 0, misses: 0, revalidations: 0, stale: 0, errors: 0, bytesServed: 0, bytesFetched: 0 })) : 0;
  const stat = (label: string, v: string | undefined) => (
    <div className="flex flex-col gap-0.5">
      <span className="text-2xs text-fg-subtle">{label}</span>
      <span className="h-4 font-mono text-xs text-fg tabular">{v ?? ""}</span>
    </div>
  );
  return (
    <div className="flex items-center gap-6 px-4 py-3">
      {stat("Build cache", u && bytes(ps.reduce((n, p) => n + p.bytes, 0)))}
      {stat("Hit rate", u && (builds ? `${Math.round(rate * 100)}%` : "-"))}
      {stat("Pull-through", m && (m.enabled ? `${bytes(mirrored)} · ${Math.round(mrate * 100)}%` : "off"))}
      <span className="flex-1" />
      <Link to="/settings/cache" className={buttonVariants({ size: "sm" })}>
        Open <ChevronRight size={14} />
      </Link>
    </div>
  );
}
