// A static site's Deployments tab (D208). Compact rows, newest first, the live
// one marked by a green dot and a "Live" pill that springs to the new row on a
// rollback (Vercel's Instant Rollback, Netlify's "Publish deploy"). Roll back
// from a row's button (on hover or focus), its ⋯ menu or its context menu,
// always after a confirmation naming what goes live. Every deployment opens on
// its own preview address (Netlify's deploy permalinks, D308): the eye button,
// P on a focused row, or the menus. The whole tab takes a
// dropped folder (Netlify's deploy dropzone, Cloudflare Pages' direct upload).
// Under the list: what Kild keeps, then the live deployment's rules.
import { useState, useSyncExternalStore, type DragEvent, type ReactNode } from "react";
import { AlertCircle, ExternalLink, Eye, FolderUp, GalleryVerticalEnd, MoreHorizontal, RotateCcw, RotateCw, X } from "lucide-react";
import { AnimatePresence, LayoutGroup, motion } from "motion/react";
import type { Resource } from "@/api/types";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { fromEntry } from "@/lib/pack";
import { useReduce, useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { openDeployment } from "@/panel/panel-store";
import { alwaysIgnored } from "@/panel/upload";
import { settingNode } from "@/settings/SettingLink";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { stateLabel, StatusDot, toneText } from "@/ui/status";
import { toast } from "@/ui/toast";
import { Truncated } from "@/ui/tooltip";
import { useStaticSite, type StaticDeploy, type StaticSite } from "./api";
import { cancelUpload, deployFolderToSite, retryUpload, useSiteUpload } from "./deploy";
import { filesLabel, IN_FLIGHT, mergeStates, originLabel, previewBlock, rollbackBlock, share } from "./logic";
import { deployMenu, goingLiveStore, openPreview, rollbackTo } from "./ops";
import { LiveDot, ServeBanner, StateSpinner, useNow } from "./parts";
import { RulesSection } from "./Rules";

const ROW_H = 52;

export function StaticDeploymentsTab({ envId, resource }: { envId: string; resource: Resource }) {
  const site = { id: resource.id, name: resource.name };
  return (
    <StaticDrop envId={envId} site={site}>
      <Body envId={envId} resource={resource} />
    </StaticDrop>
  );
}

function Body({ envId, resource }: { envId: string; resource: Resource }) {
  const q = useStaticSite(resource.id);
  const now = useNow();
  const going = useSyncExternalStore(goingLiveStore.subscribe, () => goingLiveStore.get(resource.id));
  const deployButton = (
    <Button size="sm" icon={FolderUp} onClick={() => deployFolderToSite(envId, { id: resource.id, name: resource.name })}>
      Deploy a folder
    </Button>
  );

  if (q.isPending)
    return (
      <div className="flex flex-col gap-1.5">
        <Skeleton className="mb-2 h-7 w-40" />
        {[0, 1, 2].map((i) => (
          <Skeleton key={i} className="h-[52px] rounded-[12px]" />
        ))}
      </div>
    );
  if (q.error)
    return (
      <EmptyState
        icon={GalleryVerticalEnd}
        title="Couldn't load the site"
        body={errorText(q.error)}
        action={
          <Button size="sm" icon={RotateCw} onClick={() => q.refetch()}>
            Try again
          </Button>
        }
      />
    );
  const s = q.data;
  const rows = mergeStates(s.deployments, q.deployments);
  return (
    <div className="flex flex-col">
      <ServeBanner serve={s.serve} />
      <UploadRow siteId={s.id} />
      <div className="mb-2 flex h-7 items-center gap-2">
        <h3 className="text-xs font-medium text-fg-muted">
          Deployments <span className="tabular text-fg-subtle">{rows.length}</span>
        </h3>
        <span className="ml-auto flex items-center gap-1.5">
          {s.url && (
            <Button size="sm" variant="ghost" icon={ExternalLink} onClick={() => void window.open(s.url, "_blank", "noopener,noreferrer")}>
              Open site
            </Button>
          )}
          {deployButton}
        </span>
      </div>
      {rows.length ? (
        <LayoutGroup id={`static-${s.id}`}>
          <ul className="flex flex-col gap-1.5" aria-label="Deployments, newest first">
            <AnimatePresence initial={false}>
              {rows.map((d) => (
                <Row key={d.deploymentId} site={s} d={d} now={now} live={going ? d.deploymentId === going : d.live} />
              ))}
            </AnimatePresence>
          </ul>
        </LayoutGroup>
      ) : (
        <EmptyState
          icon={GalleryVerticalEnd}
          title="Nothing deployed yet"
          body={
            s.repo
              ? `It builds from ${s.repo.replace(/^https?:\/\//, "")} when you deploy. You can also drop a folder here to deploy it as it is.`
              : "Drop the folder your build writes (dist, build, out) anywhere on this tab, or pick it. kild up --static ./dist does the same from a terminal."
          }
          action={deployButton}
        />
      )}
      <p className="mt-3 text-2xs text-pretty text-fg-subtle">
        {settingNode(`Kild keeps the files of the newest ${s.keep} deployments (static.deployments.keep), so any of them goes live again at once.`)}
        {s.previewsOff ? <> {settingNode(s.previewsOff)}</> : " Each has its own preview address, with the site's access rules, hidden from search engines."}
      </p>
      <RulesSection site={s} />
    </div>
  );
}

function Row({ site, d, now, live }: { site: StaticSite; d: StaticDeploy; now: number; live: boolean }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const menu = useContextMenu(() => deployMenu(site, d));
  const block = live ? "live" : rollbackBlock(d, site.keep);
  const flying = IN_FLIGHT.has(d.state);
  const failed = d.state === "failed" || d.state === "crashed";
  const meta = [originLabel(d), d.files ? filesLabel(d.files) : "", d.bytes ? bytes(d.bytes, 1) : "", d.by ? `by ${d.by}` : "", ago(d.createdAt, now)].filter(Boolean).join(" · ");
  const logs = () => openDeployment(site.id, d.deploymentId, "build");
  const noPreview = previewBlock(d, site);
  return (
    <motion.li
      layout="position"
      initial={{ opacity: 0, y: reduce ? 0 : -8, scale: reduce ? 1 : 0.98 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.15 } }}
      transition={spring}
      onContextMenu={menu}
      onKeyDown={(e) => {
        if (e.target !== e.currentTarget) return;
        if (e.key === "Enter") logs();
        else if (e.key.toLowerCase() === "p" && !e.metaKey && !e.ctrlKey && !e.altKey && d.previewUrl) openPreview(d.previewUrl);
      }}
      onDoubleClick={logs}
      tabIndex={0}
      aria-label={`${d.title}, ${live ? "live" : stateLabel(d.state)}`}
      style={{ height: ROW_H }}
      className={cn(
        "group relative flex cursor-default items-center gap-3 rounded-[12px] px-3 outline-none",
        "bg-[color-mix(in_oklab,var(--color-bg),var(--color-canvas)_50%)] shadow-[0_0_0_1px_var(--color-line)]",
        "transition-[box-shadow,background-color] duration-[calc(300ms*var(--k-dur,1))] ease-out hover:bg-canvas focus-visible:ring-2 focus-visible:ring-accent/60",
        live && "shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-live)_55%,transparent),inset_0_0_18px_-10px_var(--color-live)]",
        !d.kept && !live && !flying && "opacity-70",
      )}
    >
      <span className="grid w-3 shrink-0 place-items-center">
        {live ? <LiveDot /> : flying ? <StateSpinner kind={d.state === "building" ? "build" : "network"} /> : <StatusDot state={d.state} />}
      </span>
      <div className="min-w-0 flex-1">
        <div className="truncate text-[13px] leading-5 text-fg">{d.title || "Deployment"}</div>
        {failed && d.message ? (
          <Truncated className={cn("block font-mono text-[11px] leading-4", toneText.crashed)}>{d.message}</Truncated>
        ) : (
          <div className="truncate font-mono text-[11px] leading-4 text-fg-subtle tabular" title={new Date(d.createdAt).toLocaleString()}>
            {meta}
          </div>
        )}
      </div>
      {/* A fixed slot: the pill, the button or the state swap in place, so nothing moves. */}
      <div className="flex w-[8.25rem] shrink-0 items-center justify-end gap-1">
        {live ? (
          <motion.span layoutId={`static-live-${site.id}`} transition={spring} className="inline-flex h-5 items-center rounded-full bg-live/15 px-2 text-2xs font-medium text-live">
            Live
          </motion.span>
        ) : !block ? (
          <Button
            size="xs"
            variant="ghost"
            icon={RotateCcw}
            className="opacity-0 transition-[opacity,scale] group-hover:opacity-100 group-focus-within:opacity-100 focus-visible:opacity-100"
            onClick={() => rollbackTo(site, d)}
          >
            Roll back
          </Button>
        ) : (
          <span className={cn("text-2xs", flying ? toneText.building : failed ? toneText.crashed : "text-fg-subtle")}>{flying || failed ? stateLabel(d.state) : d.kept ? "" : "Cleaned up"}</span>
        )}
        {/* Always in place, shown on hover or focus: nothing moves when it appears. */}
        <IconButton
          label={noPreview ? `No preview: ${noPreview}` : "Open preview"}
          shortcut={noPreview ? undefined : ["P"]}
          icon={Eye}
          size="icon-sm"
          disabled={!!noPreview}
          className="size-6 opacity-0 transition-[opacity,scale] group-hover:opacity-100 group-focus-within:opacity-100 focus-visible:opacity-100 disabled:group-hover:opacity-40"
          onClick={() => {
            if (d.previewUrl) openPreview(d.previewUrl);
          }}
        />
        <DropdownMenu align="end" entries={deployMenu(site, d)} trigger={<IconButton label="More" icon={MoreHorizontal} size="icon-sm" className="size-6" />} />
      </div>
    </motion.li>
  );
}

const PHASE: Record<string, string> = {
  hashing: "Reading files",
  offering: "Asking the server what it has",
  sending: "Sending",
  committing: "Switching it live",
  done: "Done",
  failed: "Stopped",
};

/** The upload in this tab: progress by bytes, Cancel, and Retry (which resumes) when it stopped. */
function UploadRow({ siteId }: { siteId: string }) {
  const u = useSiteUpload(siteId);
  const spring = useSpring("bouncy");
  const p = u?.progress;
  const hashing = p?.phase === "hashing";
  const frac = !p ? 0 : hashing ? share(p.done, p.total) * 0.15 : p.phase === "sending" ? 0.15 + share(p.bytesSent, p.bytesTotal) * 0.8 : p.phase === "committing" || p.phase === "done" ? 0.97 : 0.15;
  const detail = !p
    ? ""
    : hashing
      ? `${p.done.toLocaleString("en-US")} of ${filesLabel(p.total)}`
      : p.phase === "sending"
        ? `${p.done} of ${filesLabel(p.total)} · ${bytes(p.bytesSent, 1)} of ${bytes(p.bytesTotal, 1)}${p.reused ? ` · ${p.reused.toLocaleString("en-US")} already there` : ""}`
        : "";
  return (
    <AnimatePresence initial={false}>
      {u && p && (
        <motion.div key="upload" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
          <div
            aria-live="polite"
            className={cn(
              "relative mb-3 flex h-[52px] items-center gap-3 overflow-hidden rounded-[12px] px-3",
              u.error ? "bg-danger/[0.06] shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-danger)_35%,transparent)]" : "bg-accent/[0.05] shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_35%,transparent)]",
            )}
          >
            <span className="grid w-3 shrink-0 place-items-center">{u.error ? <AlertCircle size={13} className="text-danger" aria-hidden /> : <StateSpinner kind="network" />}</span>
            <div className="min-w-0 flex-1">
              <div className="truncate text-[13px] leading-5 text-fg">
                {u.error ? `Upload of ${u.folder} stopped` : `${PHASE[p.phase]}${p.phase === "sending" || hashing ? "" : "…"} · ${u.folder}`}
              </div>
              {u.error ? (
                <Truncated className="block text-[11px] leading-4 text-danger">{u.error}</Truncated>
              ) : (
                <div className="truncate font-mono text-[11px] leading-4 text-fg-subtle tabular">{detail || `${filesLabel(u.files.length)}`}</div>
              )}
            </div>
            <span className="flex shrink-0 items-center gap-1">
              {u.error ? (
                <Button size="xs" variant="secondary" icon={RotateCw} onClick={() => retryUpload(siteId)}>
                  Resume
                </Button>
              ) : null}
              <IconButton label={u.error ? "Dismiss" : "Cancel the upload"} icon={X} size="icon-sm" className="size-6" onClick={() => cancelUpload(siteId)} />
            </span>
            {!u.error && (
              <span aria-hidden className="absolute inset-x-0 bottom-0 h-0.5 bg-accent/15">
                <span className="block h-full origin-left bg-accent transition-transform duration-300 ease-out" style={{ transform: `scaleX(${frac})` }} />
              </span>
            )}
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

const hasFiles = (e: DragEvent) => e.dataTransfer.types.includes("Files");

/** The whole tab takes a dropped folder; the overlay floats over it, so nothing moves. */
function StaticDrop({ envId, site, children }: { envId: string; site: { id: string; name: string }; children: ReactNode }) {
  // Enter and leave fire for every child the drag crosses: count them.
  const [over, setOver] = useState(0);
  const spring = useSpring("bouncy");
  const onDrop = async (e: DragEvent) => {
    e.preventDefault();
    setOver(0);
    const item = [...e.dataTransfer.items].find((i) => i.kind === "file");
    const entry = item?.webkitGetAsEntry();
    if (entry?.isDirectory) return deployFolderToSite(envId, site, await fromEntry(entry as FileSystemDirectoryEntry, alwaysIgnored()));
    toast({ title: "Drop a folder to deploy it", description: `${item?.getAsFile()?.name ?? "That"} is a single file. Drop the folder your build writes (dist, build or out): its index.html is the site's home page.`, tone: "danger" });
  };
  return (
    <div
      className="relative min-h-full"
      onDragEnter={(e) => hasFiles(e) && setOver((n) => n + 1)}
      onDragLeave={(e) => hasFiles(e) && setOver((n) => Math.max(0, n - 1))}
      onDragOver={(e) => {
        if (!hasFiles(e)) return;
        e.preventDefault();
        e.dataTransfer.dropEffect = "copy";
      }}
      onDrop={(e) => hasFiles(e) && void onDrop(e)}
    >
      {children}
      <AnimatePresence>
        {over > 0 && (
          <motion.div
            initial={{ opacity: 0, scale: 0.97 }}
            animate={{ opacity: 1, scale: 1 }}
            exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.12 } }}
            transition={spring}
            className="pointer-events-none absolute inset-0 z-10 grid place-items-center rounded-[14px] border border-dashed border-accent/60 bg-canvas/85 backdrop-blur-sm"
          >
            <div className="flex flex-col items-center gap-2 text-center">
              <FolderUp size={22} className="text-accent" aria-hidden />
              <p className="text-sm font-medium text-fg">Drop to deploy to {site.name}</p>
              <p className="max-w-64 text-2xs text-pretty text-fg-subtle">Only files the server doesn't have yet are sent. It goes live with one switch when every file is there.</p>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
