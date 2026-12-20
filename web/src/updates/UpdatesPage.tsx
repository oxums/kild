// Settings › App updates: every service of a project that follows new versions
// (core/autoupdate): what it runs, what is out, the changelog, what was saved
// before the last update, the skip list and the history. Layout follows
// macOS System Settings like the rest of Settings: an inset card of rows.
// Every row has a context menu with the same actions as its buttons; rows
// expand with a spring (height + opacity), and fixed-width status and action
// columns keep buttons from moving when a label changes.
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArchiveRestore, ArrowLeft, ArrowRight, ChevronDown, ExternalLink, MoreHorizontal, RefreshCcwDot, Rocket, Settings2, SkipForward, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import { projectsQuery } from "@/api/queries";
import { setAppContext, useAppContext } from "@/app/context";
import { problemOf } from "@/backups/logic";
import { ProblemCard } from "@/backups/parts";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Tip, Truncated } from "@/ui/tooltip";
import { BEFORE_LABEL, MODE_LABEL, STATUS_LABEL, cannotApply, hasUpdate, inFlight, showVersion, sortUpdates, statusTone, summarize, toneBg } from "./logic";
import { updateMenu } from "./menus";
import * as ops from "./ops";
import { useUpdates } from "./queries";
import type { Saved, UpdateState } from "./types";

export function UpdatesPage() {
  const navigate = useNavigate();
  const ctx = useAppContext();
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);
  const projects = useQuery(projectsQuery).data?.projects ?? [];
  const [picked, setPicked] = useState<string | null>(null);
  const projectId = picked ?? ctx.projectId ?? projects[0]?.id ?? "";
  const q = useUpdates(projectId);
  const list = sortUpdates(q.data ?? []);
  const sum = summarize(list);
  return (
    <div className="mx-auto h-full max-w-4xl overflow-y-auto px-2 pt-4 pb-24" style={{ scrollbarGutter: "stable" }}>
      <div className="mb-6 flex items-center gap-3">
        <IconButton label="Back to settings" icon={ArrowLeft} onClick={() => navigate({ to: "/settings" })} />
        <h1 className="font-display text-2xl font-semibold">App updates</h1>
        <span className="flex-1" />
        {projects.length > 1 && <Select value={projectId} onChange={setPicked} aria-label="Project" className="w-48" items={projects.map((p) => ({ value: p.id, label: p.name }))} />}
      </div>
      <p className="mb-4 text-xs text-pretty text-fg-subtle">
        Services deployed from an image or a template pick up new versions: the digest behind their tag, newer tags on their track (patch, minor, major, a pattern), or the version Kild&apos;s template recommends. Each one notifies, stages a changeset for review or applies it inside its maintenance window, after a snapshot or backup, rolling back failures. Set it per service in Settings › Updates, or for the whole project with{" "}
        <button type="button" className="text-accent underline-offset-2 outline-none hover:underline k-ring" onClick={() => navigate({ to: "/settings", search: { q: "autoupdate.default" } })}>
          the project defaults
        </button>
        .
      </p>
      <div className="mb-3 flex h-6 items-center gap-2 text-2xs">
        <Chip n={sum.attention} label="need attention" tone="crashed" />
        <Chip n={sum.ready} label="ready" tone="accent" />
        <Chip n={sum.rolling} label="rolling out or waiting" tone="building" />
      </div>
      <div className="overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
        {!projectId ? (
          <Empty>No project yet.</Empty>
        ) : q.isPending ? (
          <SkeletonRows />
        ) : q.isError ? (
          <div className="p-3">
            <ProblemCard problem={problemOf(q.error)} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />
          </div>
        ) : !list.length ? (
          <Empty>No service of this project follows new versions yet. Open a service deployed from an image, then Settings › Updates, or turn it on for every service with the project defaults.</Empty>
        ) : (
          list.map((u, i) => <Row key={u.environmentId + u.resourceId} u={u} first={i === 0} />)
        )}
      </div>
    </div>
  );
}

function Chip({ n, label, tone }: { n: number; label: string; tone: keyof typeof toneBg }) {
  return (
    <span className={cn("flex items-center gap-1.5 rounded-full bg-tint/[0.05] px-2 py-0.5 text-fg-muted transition-opacity duration-200", !n && "opacity-40")}>
      <span className={cn("size-1.5 rounded-full", toneBg[tone])} />
      <span className="tabular">{n}</span> {label}
    </span>
  );
}

const rowCls = "group flex min-h-14 items-center gap-3 px-4 py-2.5";
const Empty = ({ children }: { children: ReactNode }) => <p className="px-4 py-8 text-center text-xs text-pretty text-fg-subtle">{children}</p>;
const SkeletonRows = () => (
  <>
    {[0, 1, 2].map((i) => (
      <div key={i} className={rowCls}>
        <Skeleton className="size-5 rounded-xs" />
        <Skeleton className="h-4 flex-1" />
        <Skeleton className="h-4 w-36" />
        <Skeleton className="h-6 w-[11.5rem]" />
      </div>
    ))}
  </>
);

function Row({ u, first }: { u: UpdateState; first: boolean }) {
  const [open, setOpen] = useState(false);
  const spring = useSpring("snappy");
  const menu = useContextMenu(() => updateMenu(u));
  const status = u.status || "up-to-date";
  const busy = inFlight(u);
  const pending = hasUpdate(u);
  const tip = u.error || u.waiting || (u.windowOpens && status === "waiting" ? `Window opens ${new Date(u.windowOpens).toLocaleString()}` : "") || (u.nextCheck ? `Next check in ${ago(u.nextCheck).replace(/ ago$/, "")}` : u.checkedAt ? `Checked ${ago(u.checkedAt)}` : "Not checked yet");
  const [repo] = (u.image ?? "").split(/[:@](?=[^/]*$)/);
  return (
    <>
      {!first && <div className="mx-4 h-px bg-line" />}
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button */}
      <div onContextMenu={menu}>
        <div className={rowCls}>
          <button type="button" aria-expanded={open} aria-label={open ? "Hide details" : "Show details"} onClick={() => setOpen((v) => !v)} className="grid size-5 place-items-center rounded-xs text-fg-subtle outline-none hover:text-fg k-ring">
            <motion.span animate={{ rotate: open ? 0 : -90 }} transition={spring} className="grid place-items-center">
              <ChevronDown size={13} />
            </motion.span>
          </button>
          <div className="min-w-0 flex-1">
            <div className="flex items-center gap-2 text-[13px] text-fg">
              <span className="truncate">{u.name}</span>
              <span className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-[10px] leading-4 font-medium text-fg-muted">{MODE_LABEL[u.mode] ?? u.mode}</span>
              <span className="shrink-0 text-[10px] text-fg-subtle">
                {u.source === "template" ? "template" : u.source === "base" ? "base image" : u.track ?? "digest"}
                {u.window ? " · window" : ""}
              </span>
            </div>
            <div className="flex min-w-0 items-center gap-1.5 font-mono text-2xs text-fg-subtle">
              <span className="truncate">{repo}</span>
              <span className="shrink-0">{showVersion(u.current) || "?"}</span>
              {pending && (
                <>
                  <ArrowRight size={10} className="shrink-0 text-accent" aria-hidden />
                  <span className="shrink-0 text-accent">{showVersion(u.latest)}</span>
                </>
              )}
              {u.changelog && (
                <Tip content="Changelog">
                  <a href={u.changelog} target="_blank" rel="noopener noreferrer" aria-label="Changelog" className="grid shrink-0 place-items-center rounded-xs text-fg-subtle outline-none hover:text-accent k-ring">
                    <ExternalLink size={11} />
                  </a>
                </Tip>
              )}
            </div>
          </div>
          {/* Fixed width: the label changing (Deploying → Watching) never moves the buttons. */}
          <span className="flex w-36 shrink-0 items-center gap-2 text-xs text-fg-muted">
            <span className="relative grid size-2 shrink-0 place-items-center" aria-hidden>
              {busy && <span className={cn("absolute inset-[-3px] animate-ping rounded-full opacity-40", toneBg[statusTone(status)])} />}
              <span className={cn("size-2 rounded-full transition-colors duration-300", toneBg[statusTone(status)])} />
            </span>
            <Tip content={tip}>
              <span className="truncate">{STATUS_LABEL[status]}</span>
            </Tip>
          </span>
          <span className="flex w-[11.5rem] shrink-0 justify-end gap-1.5">
            {pending && !busy ? (
              <>
                <IconButton label="Skip this version" size="icon-sm" icon={SkipForward} onClick={() => ops.skip(u)} />
                <Button size="sm" variant="primary" icon={Rocket} disabled={!!cannotApply(u)} onClick={() => ops.apply(u)}>
                  {u.status === "staged" ? "Review" : "Update"}
                </Button>
              </>
            ) : (
              <Button size="sm" icon={RefreshCcwDot} disabled={busy} onClick={() => ops.check(u.resourceId, u.name)}>
                Check
              </Button>
            )}
            <IconButton label="More" size="icon-sm" icon={MoreHorizontal} onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, updateMenu(u))} />
          </span>
        </div>
        <AnimatePresence initial={false}>
          {open && (
            <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
              <Details u={u} />
            </motion.div>
          )}
        </AnimatePresence>
      </div>
    </>
  );
}

function Details({ u }: { u: UpdateState }) {
  const shown = useSetting("ui.updates.history_shown");
  const [all, setAll] = useState(false);
  const history = u.history ?? [];
  const saved = u.saved ?? [];
  const skipped = u.skipped ?? [];
  return (
    <div className="flex flex-col gap-3 px-4 pb-4 pl-12 text-2xs">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-fg-subtle">
        <span>{u.follow ?? u.image}</span>
        <span>{BEFORE_LABEL[u.before ?? "none"]}</span>
        {u.window && <span className="font-mono">window {u.window} UTC</span>}
        <span className="flex-1" />
        <Button size="xs" variant="ghost" icon={Settings2} onClick={() => ops.openSettings(u)}>
          Settings
        </Button>
      </div>
      {(u.error || u.waiting) && <p className={cn("text-pretty", u.error ? "text-crashed" : "text-fg-muted")}>{u.error || u.waiting}</p>}
      {u.changesetId && <p className="text-pretty text-fg-muted">Staged as a changeset: Update applies it and deploys; Skip discards it.</p>}
      {saved.length > 0 && (
        <div className="flex flex-col gap-1">
          <div className="flex items-center gap-2 font-medium text-fg-muted">
            Saved before the last update
            <span className="flex-1" />
            <Button size="xs" variant="ghost" icon={ArchiveRestore} onClick={() => ops.restore(u)}>
              Restore…
            </Button>
          </div>
          {saved.map((s) => (
            <SavedLine key={s.kind + s.id} s={s} />
          ))}
        </div>
      )}
      {skipped.length > 0 && (
        <div className="flex flex-wrap items-center gap-1.5">
          <span className="font-medium text-fg-muted">Skipped</span>
          {skipped.map((v) => (
            <span key={v} className="flex items-center gap-1 rounded-full bg-tint/[0.06] py-0.5 pr-1 pl-2 font-mono text-fg-muted">
              {showVersion(v)}
              <IconButton label={`Offer ${showVersion(v)} again`} size="icon-sm" className="size-4" icon={X} onClick={() => ops.unskip(u, v)} />
            </span>
          ))}
        </div>
      )}
      <ol className="flex flex-col gap-1.5">
        {!history.length && <li className="text-fg-subtle">Nothing yet.</li>}
        {(all ? history : history.slice(0, shown)).map((e) => (
          <li key={`${e.at}-${e.action}-${e.to ?? ""}`} className="flex items-baseline gap-2">
            <span className="w-16 shrink-0 text-fg-subtle tabular">{ago(e.at)}</span>
            <span className={cn("w-20 shrink-0 font-medium", e.action === "failed" || e.action === "rolled-back" || e.action === "error" ? "text-crashed" : e.action === "updated" ? "text-live" : "text-fg-muted")}>{e.action}</span>
            <span className="min-w-0 text-pretty text-fg-muted">
              {e.message}
              {e.changelog && (
                <a href={e.changelog} target="_blank" rel="noopener noreferrer" className="ml-1.5 text-accent underline-offset-2 hover:underline">
                  changelog
                </a>
              )}
            </span>
          </li>
        ))}
      </ol>
      {history.length > shown && (
        <button type="button" className="self-start text-accent outline-none hover:underline k-ring" onClick={() => setAll((v) => !v)}>
          {all ? "Show less" : `Show all ${history.length}`}
        </button>
      )}
    </div>
  );
}

function SavedLine({ s }: { s: Saved }) {
  return (
    <div className="flex items-center gap-2 text-fg-muted">
      <span className={cn("size-1.5 rounded-full", s.state === "done" ? "bg-live" : s.state === "failed" ? "bg-crashed" : "bg-building")} />
      <span className="w-16 shrink-0">{s.kind}</span>
      <span className="min-w-0 truncate">{s.name || s.id}</span>
      <span className="font-mono text-fg-subtle">{s.id}</span>
      {s.error && <Truncated className="text-crashed">{s.error}</Truncated>}
    </div>
  );
}
