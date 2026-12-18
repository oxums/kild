// Settings › Build cache: the build cache instances, usage per project and
// service with hit rates (prune and clear with typed confirmation), the
// registry's pull-through cache per upstream (stats, check, empty, the
// containerd / BuildKit config), and the node's pulled images (disk in use
// and unused, prune unused, remove one). Image updates moved to Settings › App updates (web/src/updates).
// Layout follows macOS System Settings like the rest of Settings: inset cards
// of rows; every row has a context menu with the same actions as its buttons.
import { useNavigate } from "@tanstack/react-router";
import { ArrowLeft, Boxes, ChevronDown, Cloud, CloudOff, HardDrive, MoreHorizontal, Package, Scissors, Server, Wifi, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import { setAppContext } from "@/app/context";
import { problemOf } from "@/backups/logic";
import { ProblemCard } from "@/backups/parts";
import { SettingText } from "@/settings/SettingLink";
import { cn } from "@/lib/cn";
import { ago, bytes, duration } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { CheckButton } from "@/ui/check-button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import type { MenuEntry } from "@/ui/menu-types";
import { SwapLabel } from "@/ui/swap-label";
import { Tip, Truncated } from "@/ui/tooltip";
import { capPct, hitColor, hitTone, mirrorHitRate, prunePct, sortUsage } from "./logic";
import { imageMenu, projectMenu, serviceMenu, upstreamMenu } from "./menus";
import * as ops from "./ops";
import { useCacheUsage, useImagePrune, useMirrorHosts, useMirrors, useNodeImages } from "./queries";
import type { CacheInstance, CacheProjectUsage, CacheServiceUsage, MirrorUpstream, NodeImage } from "./types";

export function CachePage() {
  const navigate = useNavigate();
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);
  return (
    <div className="mx-auto h-full max-w-4xl overflow-y-auto px-2 pt-4 pb-24" style={{ scrollbarGutter: "stable" }}>
      <div className="mb-6 flex items-center gap-3">
        <IconButton label="Back to settings" icon={ArrowLeft} onClick={() => navigate({ to: "/settings" })} />
        <h1 className="font-display text-2xl font-semibold">Build cache</h1>
        <span className="flex-1" />
        <span className="text-xs text-fg-subtle">Faster rebuilds, fewer pulls from Docker Hub.</span>
      </div>
      <Usage />
      <Mirrors />
      <Images />
    </div>
  );
}

function Section({ id, title, icon: Icon, blurb, action, children }: { id?: string; title: string; icon: LucideIcon; blurb?: ReactNode; action?: ReactNode; children: ReactNode }) {
  return (
    <section id={id} className="mb-9 scroll-mt-4">
      <header className="mb-2 flex min-h-7 items-center gap-2.5">
        <span className="grid size-6 place-items-center rounded-[7px] bg-surface-3 text-fg">
          <Icon size={13} strokeWidth={2} />
        </span>
        <h2 className="text-[15px] font-medium">{title}</h2>
        <span className="flex-1" />
        {action}
      </header>
      {blurb && <p className="mb-3 text-xs text-pretty text-fg-subtle">{blurb}</p>}
      <div className="overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">{children}</div>
    </section>
  );
}

const rowCls = "group flex min-h-13 items-center gap-3 px-4 py-2.5";
const Divider = () => <div className="mx-4 h-px bg-line" />;
const SkeletonRows = ({ n = 2 }: { n?: number }) => (
  <>
    {Array.from({ length: n }, (_, i) => (
      <div key={i} className={rowCls}>
        <Skeleton className="size-7 rounded-md" />
        <Skeleton className="h-4 flex-1" />
        <Skeleton className="h-4 w-20" />
      </div>
    ))}
  </>
);
const Empty = ({ children }: { children: ReactNode }) => <p className="px-4 py-6 text-center text-xs text-pretty text-fg-subtle">{children}</p>;
const Failed = ({ error, retry }: { error: unknown; retry(): void }) => (
  <div className="p-3">
    <ProblemCard problem={problemOf(error)} actions={<Button size="sm" onClick={retry}>Retry</Button>} />
  </div>
);
const More = ({ menu }: { menu: () => MenuEntry[] }) => (
  <IconButton label="More" size="icon-sm" icon={MoreHorizontal} onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, menu())} />
);

/** A bar that grows from the left with a spring (scaleX only, so nothing reflows). */
function Bar({ pct, color, className }: { pct: number; color: string; className?: string }) {
  const spring = useSpring("gentle");
  return (
    <span className={cn("relative block h-1.5 overflow-hidden rounded-full bg-tint/[0.06]", className)}>
      <motion.span className={cn("absolute inset-0 origin-left rounded-full", color)} initial={{ scaleX: 0 }} animate={{ scaleX: Math.max(0, Math.min(1, pct / 100)) }} transition={spring} />
    </span>
  );
}

/** Hit rate: a fixed-width bar and percentage, coloured by ui.cache.hit_rate_good. */
function HitRate({ rate, builds, title }: { rate: number; builds: number; title?: string }) {
  const good = useSetting("ui.cache.hit_rate_good");
  const tone = hitTone(rate, builds, good);
  return (
    <Tip content={title ?? (builds ? `${Math.round(rate * 100)}% of build steps came from the cache over the last ${builds} ${builds === 1 ? "build" : "builds"}` : "No builds recorded yet")}>
      <span className="flex w-28 shrink-0 items-center gap-2">
        <Bar pct={rate * 100} color={hitColor[tone]} className="flex-1" />
        <span className="w-8 text-right font-mono text-2xs text-fg-muted tabular">{builds ? `${Math.round(rate * 100)}%` : "—"}</span>
      </span>
    </Tip>
  );
}

// ---------------------------------------------------------------- usage

function Usage() {
  const q = useCacheUsage();
  const instances = q.data?.instances ?? [];
  const projects = sortUsage(q.data?.projects ?? []);
  const total = projects.reduce((n, p) => n + p.bytes, 0);
  return (
    <>
      <Section
        title="Build caches"
        icon={HardDrive}
        blurb="Where BuildKit keeps layers between builds. Add or configure them in Components (bc/local, bc/registry, bc/s3); a shared one lets several build nodes reuse each other's work."
      >
        {q.isPending ? <SkeletonRows n={1} /> : q.isError ? <Failed error={q.error} retry={() => q.refetch()} /> : !instances.length ? <Empty>No build cache is configured, so every build starts from scratch. Add bc/local in Components to cache on this host.</Empty> : instances.map((c, i) => <InstanceRow key={c.id} c={c} first={i === 0} />)}
      </Section>
      <Section
        title="Usage"
        icon={Boxes}
        blurb={
          <>
            Per project and service, largest first. Hit rate is the share of build steps BuildKit skipped because a cached layer matched.
            {q.data?.nextPrune && <> Next automatic prune {ago(q.data.nextPrune).replace(/ ago$/, "")}.</>}
          </>
        }
        action={q.data && <span className="font-mono text-xs text-fg-muted tabular">{bytes(total)} total</span>}
      >
        {q.isPending ? <SkeletonRows n={3} /> : q.isError ? <Failed error={q.error} retry={() => q.refetch()} /> : !projects.length ? <Empty>Nothing cached yet. The first build of a service fills its cache.</Empty> : projects.map((p, i) => <ProjectBlock key={p.id} p={p} maxAgeMs={q.data!.maxAgeMs} first={i === 0} />)}
      </Section>
    </>
  );
}

function InstanceRow({ c, first }: { c: CacheInstance; first: boolean }) {
  const Icon = c.component === "bc/s3" ? Cloud : c.component === "bc/registry" ? Server : c.none ? CloudOff : HardDrive;
  return (
    <>
      {!first && <Divider />}
      <div className={rowCls}>
        <span className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">
          <Icon size={14} />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2 text-[13px] text-fg">
            {c.name}
            <span className="font-mono text-2xs text-fg-subtle">{c.component}</span>
            {c.shared && <span className="rounded-full bg-accent/14 px-1.5 text-[10px] leading-4 font-medium text-accent">shared</span>}
          </div>
          <Truncated as="div" className={cn("text-2xs", c.error ? "text-crashed" : "text-fg-subtle")}>{c.error ?? (c.none ? "Stores nothing: builds never reuse layers." : c.lastHitMs ? `Last used ${ago(c.lastHitMs)}` : "Not used yet")}</Truncated>
        </div>
        <span className="w-36 text-right font-mono text-xs text-fg-muted tabular">
          {bytes(c.bytes)} <span className="text-fg-subtle">· {c.entries} {c.entries === 1 ? "scope" : "scopes"}</span>
        </span>
      </div>
    </>
  );
}

function ProjectBlock({ p, maxAgeMs, first }: { p: CacheProjectUsage; maxAgeMs: number; first: boolean }) {
  const shown = useSetting("ui.cache.services_shown");
  const [all, setAll] = useState(false);
  const spring = useSpring("snappy");
  const services = p.services ?? [];
  const list = all ? services : services.slice(0, shown);
  const menu = useContextMenu(() => projectMenu(p, maxAgeMs));
  const pct = capPct(p);
  return (
    <div>
      {!first && <div className="h-px bg-line" />}
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button */}
      <div className={cn(rowCls, "bg-tint/[0.015]")} onContextMenu={menu}>
        <div className="min-w-0 flex-1">
          <div className="text-[13px] font-medium text-fg">{p.name}</div>
          <div className="mt-1 flex items-center gap-2">
            {p.maxBytes > 0 ? (
              <Tip content={`${bytes(p.bytes)} of the ${bytes(p.maxBytes)} limit (cache.prune.max_bytes)`}>
                <span className="flex w-48 items-center gap-2">
                  <Bar pct={pct} color={pct >= 90 ? "bg-warning" : "bg-accent"} className="flex-1" />
                  <span className="font-mono text-2xs text-fg-subtle tabular">{Math.round(pct)}%</span>
                </span>
              </Tip>
            ) : (
              <span className="text-2xs text-fg-subtle">No size limit</span>
            )}
          </div>
        </div>
        <HitRate rate={p.hitRate} builds={p.builds} />
        <span className="w-20 text-right font-mono text-xs text-fg tabular">{bytes(p.bytes)}</span>
        <Button size="sm" icon={Scissors} onClick={() => ops.pruneProject(p, maxAgeMs)}>
          Prune
        </Button>
        <More menu={() => projectMenu(p, maxAgeMs)} />
      </div>
      {!services.length ? (
        <p className="px-4 pb-3 pl-8 text-2xs text-fg-subtle">No service of this project has built yet.</p>
      ) : (
        <AnimatePresence initial={false}>
          {list.map((s) => (
            <motion.div key={s.id} initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} transition={spring} className="overflow-hidden">
              <ServiceRow projectId={p.id} s={s} />
            </motion.div>
          ))}
        </AnimatePresence>
      )}
      {services.length > shown && (
        <button type="button" onClick={() => setAll((v) => !v)} className="flex w-full items-center gap-1 px-4 py-2 pl-8 text-2xs text-fg-muted outline-none hover:text-fg k-ring">
          <motion.span animate={{ rotate: all ? 180 : 0 }} transition={spring} className="grid place-items-center">
            <ChevronDown size={12} />
          </motion.span>
          {all ? "Show fewer" : `Show all ${services.length}`}
        </button>
      )}
    </div>
  );
}

function ServiceRow({ projectId, s }: { projectId: string; s: CacheServiceUsage }) {
  const menu = useContextMenu(() => serviceMenu(projectId, s));
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button
    <div className="group flex min-h-10 items-center gap-3 py-1.5 pr-4 pl-8" onContextMenu={menu}>
      <div className="min-w-0 flex-1">
        <div className="truncate text-[13px] text-fg">{s.name}</div>
        <div className="truncate text-2xs text-fg-subtle">
          {s.builds ? `${s.cachedSteps}/${s.steps} steps cached · ${duration(s.avgBuildMs)} average build` : "No builds recorded"}
          {s.lastBuildAt && ` · built ${ago(s.lastBuildAt)}`}
        </div>
      </div>
      <HitRate rate={s.hitRate} builds={s.builds} />
      <span className="w-20 text-right font-mono text-xs text-fg-muted tabular">{bytes(s.bytes)}</span>
      {/* Visible on hover and focus so the row stays calm; always in the menu. */}
      <span className="flex w-7 justify-end opacity-0 transition-opacity group-focus-within:opacity-100 group-hover:opacity-100">
        <More menu={() => serviceMenu(projectId, s)} />
      </span>
    </div>
  );
}

// ---------------------------------------------------------------- pull-through

function Mirrors() {
  const q = useMirrors();
  const [hosts, setHosts] = useState<string | null>(null);
  const v = q.data;
  const ups = v?.upstreams ?? [];
  return (
    <Section
      title="Pull-through cache"
      icon={Cloud}
      blurb={
        <>
          Kild's registry keeps a copy of every image pulled through it, so repeated pulls skip Docker Hub's rate limit and keep working when the upstream is down. Tags are re-checked with a free HEAD request after registry.mirror.tag_ttl.
          {v?.registry && (
            <>
              {" "}
              Pull <code className="font-mono text-fg-muted">{`${v.registry}/${v.prefix}/docker.io/library/nginx`}</code>, or point containerd and BuildKit at it.
            </>
          )}
        </>
      }
      action={
        v?.enabled && (
          <span className="flex gap-1.5">
            <Button size="sm" variant="ghost" onClick={() => setHosts("")}>
              Client config
            </Button>
            <Button size="sm" icon={Scissors} onClick={() => ops.pruneMirrors()}>
              Evict now
            </Button>
          </span>
        )
      }
    >
      {q.isPending ? (
        <SkeletonRows n={3} />
      ) : q.isError ? (
        <Failed error={q.error} retry={() => q.refetch()} />
      ) : !v?.enabled ? (
        <Empty>
          <SettingText text="The pull-through cache is off. Turn on registry.mirror.enabled to cache images from Docker Hub, GHCR and others." />
        </Empty>
      ) : (
        <>
          {v.problems?.map((p) => (
            <div key={p} className="px-3 pt-3">
              <ProblemCard problem={{ code: "upstream", what: "An upstream entry was skipped", why: p, fix: "Fix the entry in registry.mirror.upstreams (Settings › Registry)." }} />
            </div>
          ))}
          {!ups.length ? <Empty>
              <SettingText text="No upstream is enabled in registry.mirror.upstreams." />
            </Empty> : ups.map((u, i) => <UpstreamRow key={u.name} u={u} first={i === 0} onHosts={() => setHosts(u.name)} />)}
        </>
      )}
      <HostsDialog upstream={hosts} onClose={() => setHosts(null)} />
    </Section>
  );
}

// ---------------------------------------------------------------- pulled images

function Images() {
  const q = useNodeImages();
  const v = q.data;
  const spring = useSpring("bouncy");
  const pct = (n: number) => (v?.totalBytes ? (n / v.totalBytes) * 100 : 0);
  return (
    <Section
      title="Pulled images"
      icon={Package}
      blurb="Images this node pulled to run your services and sandboxes, largest first. Ones nothing runs only take disk: prune them, and a rollback or sandbox that needs one pulls it again."
      action={
        v && (
          <span className="flex items-center gap-3">
            <span className="font-mono text-xs text-fg-muted tabular">{bytes(v.totalBytes)} total</span>
            <PruneButton unused={v.unused} unusedBytes={v.unusedBytes} />
          </span>
        )
      }
    >
      {q.isPending ? (
        <SkeletonRows n={3} />
      ) : q.isError ? (
        <Failed error={q.error} retry={() => q.refetch()} />
      ) : !v?.images.length ? (
        <Empty>No images pulled yet. The first deploy from an image fills this list.</Empty>
      ) : (
        <>
          <div className="px-4 pt-3.5 pb-3">
            {/* In use, then unused, side by side; each segment springs to its share (scaleX, nothing reflows). */}
            <span className="relative block h-2 overflow-hidden rounded-full bg-tint/[0.06]">
              <motion.span className="absolute inset-y-0 left-0 w-full origin-left rounded-l-full bg-live" initial={{ scaleX: 0 }} animate={{ scaleX: pct(v.inUseBytes) / 100 }} transition={spring} />
              <motion.span
                className="absolute inset-y-0 w-full origin-left bg-warning/70"
                style={{ left: `${pct(v.inUseBytes)}%` }}
                initial={{ scaleX: 0 }}
                animate={{ scaleX: pct(v.unusedBytes) / 100 }}
                transition={{ ...spring, delay: 0.05 }}
              />
            </span>
            <div className="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-2xs text-fg-subtle">
              <span className="flex items-center gap-1.5">
                <span className="size-2 rounded-full bg-live" />
                In use <span className="font-mono text-fg-muted tabular">{bytes(v.inUseBytes)}</span>
              </span>
              <span className="flex items-center gap-1.5">
                <span className="size-2 rounded-full bg-warning/70" />
                Unused <span className="font-mono text-fg-muted tabular">{bytes(v.unusedBytes)}</span>
                {v.unused > 0 && <>({v.unused} {v.unused === 1 ? "image" : "images"})</>}
              </span>
            </div>
          </div>
          <Divider />
          {v.images.map((im, i) => (
            <ImageRow key={`${im.namespace ?? ""}|${im.ref}`} im={im} first={i === 0} />
          ))}
        </>
      )}
    </Section>
  );
}

/**
 * "Prune unused", then "Counting…" while the server lists what goes, then
 * "Pruning… 42%" over a fill that springs to each step (scaleX: no reflow).
 * Every label sits in one grid cell sized to the widest and the number has a
 * fixed tabular slot, so the button never changes width. A prune someone else
 * started shows here too (the progress is live for every admin).
 */
function PruneButton({ unused, unusedBytes }: { unused: number; unusedBytes: number }) {
  const live = useImagePrune();
  const [asked, setAsked] = useState(false); // ours: confirmed, no progress yet
  const spring = useSpring("bouncy");
  const running = live?.state === "running";
  const phase = running ? "running" : asked ? "counting" : "idle";
  const pct = running ? prunePct(live) : 0;
  return (
    <Button
      size="sm"
      icon={Scissors}
      disabled={!unused && phase === "idle"}
      className="isolate overflow-hidden"
      title={running && live.current ? `Removing ${live.current} (${live.done} of ${live.total})` : undefined}
      onClick={() => {
        if (phase !== "idle") return;
        void ops.pruneImages(unused, unusedBytes, () => setAsked(true)).finally(() => setAsked(false));
      }}
    >
      <AnimatePresence>
        {running && (
          <motion.span
            aria-hidden
            className="absolute inset-0 -z-10 origin-left bg-accent/25"
            initial={{ scaleX: 0 }}
            animate={{ scaleX: pct / 100, opacity: 1 }}
            exit={{ scaleX: 1, opacity: 0 }}
            transition={spring}
          />
        )}
      </AnimatePresence>
      <span aria-live="polite">
        <SwapLabel
          active={phase}
          items={{
            idle: "Prune unused",
            counting: "Counting…",
            running: (
              <>
                Pruning… <span className="inline-block w-[4ch] text-right tabular">{pct}%</span>
              </>
            ),
          }}
        />
      </span>
    </Button>
  );
}

function ImageRow({ im, first }: { im: NodeImage; first: boolean }) {
  const menu = useContextMenu(() => imageMenu(im));
  const at = im.ref.lastIndexOf(":");
  const [name, tag] = at > im.ref.lastIndexOf("/") ? [im.ref.slice(0, at), im.ref.slice(at + 1)] : [im.ref, ""];
  return (
    <>
      {!first && <Divider />}
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button */}
      <div className={rowCls} onContextMenu={menu}>
        <span className={cn("grid size-7 shrink-0 place-items-center rounded-md bg-surface-3", im.inUse ? "text-live" : "text-fg-subtle")}>
          <Package size={14} />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2 text-[13px] text-fg">
            <span className="truncate" title={im.ref}>
              {name}
              {tag && <span className="text-fg-subtle">:{tag}</span>}
            </span>
            {im.namespace && (
              <Tip content={`Pulled for sandboxes (containerd namespace ${im.namespace})`}>
                <span className="shrink-0 rounded-full bg-accent/14 px-1.5 text-[10px] leading-4 font-medium text-accent">sandbox</span>
              </Tip>
            )}
          </div>
          <div className="truncate text-2xs text-fg-subtle">
            {im.inUse ? <span className="text-live">In use</span> : "Unused"}
            {im.sandboxes?.length ? ` by ${im.sandboxes.length === 1 ? "sandbox" : "sandboxes"} ${im.sandboxes.map((x) => x.name || x.id).join(", ")}` : ""}
            {im.createdAt && ` · pulled ${ago(im.createdAt)}`}
          </div>
        </div>
        <span className="w-20 text-right font-mono text-xs text-fg-muted tabular">{bytes(im.sizeBytes)}</span>
        <More menu={() => imageMenu(im)} />
      </div>
    </>
  );
}

function UpstreamRow({ u, first, onHosts }: { u: MirrorUpstream; first: boolean; onHosts(): void }) {
  const menu = useContextMenu(() => upstreamMenu(u, onHosts));
  const rate = mirrorHitRate(u.stats);
  const requests = u.stats.hits + u.stats.revalidations + u.stats.stale + u.stats.misses;
  return (
    <>
      {!first && <Divider />}
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button */}
      <div className={cn(rowCls, !u.enabled && "opacity-55")} onContextMenu={menu}>
        <span className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">
          <Server size={14} />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2 text-[13px] text-fg">
            {u.name}
            {!u.enabled && <span className="rounded-full bg-tint/[0.07] px-1.5 text-[10px] leading-4 font-medium text-fg-muted">off</span>}
            {u.stats.stale > 0 && (
              <Tip content="Tags served from the cache while the upstream could not be reached">
                <span className="rounded-full bg-warning/15 px-1.5 text-[10px] leading-4 font-medium text-warning">{u.stats.stale} stale</span>
              </Tip>
            )}
          </div>
          <div className={cn("truncate text-2xs", u.stats.lastError ? "text-crashed" : "text-fg-subtle")}>
            {u.stats.lastError ? `${u.stats.lastError}${u.stats.lastErrorAt ? ` · ${ago(u.stats.lastErrorAt)}` : ""}` : `${u.images} ${u.images === 1 ? "image" : "images"} · ${bytes(u.stats.bytesServed)} served, ${bytes(u.stats.bytesFetched)} fetched${u.stats.lastUsed ? ` · used ${ago(u.stats.lastUsed)}` : ""}`}
          </div>
        </div>
        <HitRate rate={rate} builds={requests} title={requests ? `${Math.round(rate * 100)}% of ${requests} requests answered without downloading from ${u.name}` : "No pulls yet"} />
        <span className="w-20 text-right font-mono text-xs text-fg-muted tabular">{bytes(u.bytes)}</span>
        <CheckButton icon={Wifi} run={() => ops.checkMirror(u.name)}>
          Check
        </CheckButton>
        <More menu={() => upstreamMenu(u, onHosts)} />
      </div>
    </>
  );
}

function HostsDialog({ upstream, onClose }: { upstream: string | null; onClose(): void }) {
  const q = useMirrorHosts(upstream !== null);
  const [kind, setKind] = useState<"containerd" | "buildkit">("containerd");
  const hs = (q.data ?? []).filter((h) => !upstream || h.upstream === upstream);
  const text = kind === "containerd" ? hs.map((h) => `# /etc/containerd/certs.d/${h.upstream}/hosts.toml\n${h.hostsToml}`).join("\n") : [...hs.map((h) => h.buildkitToml), ...(hs[0] ? [`# The cache speaks plain HTTP on loopback.\n[registry."${hs[0].mirror.split("/")[0]}"]\n  http = true\n`] : [])].join("\n");
  return (
    <Dialog
      open={upstream !== null}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title={upstream ? `Pull ${upstream} images through Kild` : "Pull images through Kild"}
      description="Clients that use these files fetch from the cache first and fall back to the upstream on their own. Kild writes the containerd files itself when registry.mirror.containerd_hosts_dir is set."
      footer={<Button onClick={onClose}>Done</Button>}
    >
      <div className="flex flex-col gap-3">
        <div className="flex items-center gap-2">
          <Segmented
            value={kind}
            onChange={setKind}
            size="sm"
            aria-label="Client"
            items={[
              { value: "containerd", label: "containerd" },
              { value: "buildkit", label: "BuildKit" },
            ]}
          />
          <span className="flex-1" />
          <CopyButton text={text} what={kind === "containerd" ? "hosts.toml" : "buildkitd.toml section"} />
        </div>
        {/* Fixed height: switching tabs or loading never resizes the dialog. */}
        <pre className="h-72 overflow-auto rounded-md bg-surface-2 p-3 font-mono text-2xs leading-relaxed text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">{q.isPending ? "Loading…" : q.isError ? problemOf(q.error).what : text || "No upstream is enabled."}</pre>
        <p className="text-2xs text-fg-subtle">{kind === "containerd" ? "Restart nothing: containerd reads hosts.toml on every pull. Docker Engine uses its own registry-mirrors setting and only for Docker Hub." : "Add to buildkitd.toml and restart buildkitd."}</p>
      </div>
    </Dialog>
  );
}
