// Settings › Updates: the running version, the channel, a one-click update
// with live progress, rollback, and history. The ui.update.* and update.*
// settings list under it.
//
// Researched before designing (cited in the commit): macOS Software Update
// (one primary action, release notes inline, "Update Now"), Chrome's About
// page (the check runs on open; relaunch prompt once installed), Sparkle's
// update alert (version, notes, install / remind), Coolify's upgrade dialog
// (the dashboard goes away during the upgrade and comes back on its own), and
// the Linear/Vercel deploy steppers for step-by-step progress. The server
// restarts mid-update, so failed polls show "Reconnecting" (loading.dev atom)
// instead of an error, and a finished update reloads into the new UI by itself.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Check, ChevronDown, CircleAlert, Copy, Download, ExternalLink, Fingerprint, History, RefreshCw, RotateCcw, ScrollText, ShieldCheck, ShieldAlert, Undo2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { Markdown } from "@/assistant/Markdown";
import { useLiveStatus } from "@/live/LiveProvider";
import { copy } from "@/panel/ops";
import { writeSetting } from "@/settings/screen-write";
import { Held } from "@/settings/held";
import { useResolvedSetting, useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Dialog } from "@/ui/dialog";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerAtom, SpinnerClassic } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { AutoHeight } from "@/ui/swap";
import { Tip, Truncated } from "@/ui/tooltip";
import { updates } from "./api";
import { bareVersion, commandOf, digestOf, notesPreview, previousVersion, progressOf, STEPS, stepIndex, viewOf } from "./logic";
import type { Channel, UpdateError, UpdateStatus } from "./types";

export const updateKey = ["update"] as const;
const active = (s?: UpdateStatus) => !!s && (!!s.pending || (s.run?.phase === "running" && !s.stale));
const errText = (e: unknown) => (e instanceof ApiError ? [e.message, e.detail].filter(Boolean).join(": ") : String(e));

/** The update status, polled fast while a run is active and slowly otherwise. */
export function useUpdateStatus() {
  const poll = useSetting("ui.update.poll_interval");
  const idle = useSetting("ui.update.idle_poll_interval");
  return useQuery({
    queryKey: updateKey,
    queryFn: () => updates.status(),
    refetchInterval: (q) => (active(q.state.data) ? poll : idle),
    retry: false,
    staleTime: 2_000,
    meta: { asks: true }, // no answer while it updates is the restart
  });
}

export function UpdatesCard() {
  const qc = useQueryClient();
  const q = useUpdateStatus();
  const s = q.data;
  const [dismissed, setDismissed] = useState<string>();
  const view = viewOf(s, dismissed);
  const reconnecting = q.isError && active(s);
  // The server is back (the live socket reconnected): ask at once, so the progress moves on now
  // and not at the next poll; a request still hanging from before the restart is replaced.
  const live = useLiveStatus();
  const wasDown = useRef(false);
  useEffect(() => {
    if (live !== "open") wasDown.current = true;
    else if (wasDown.current) {
      wasDown.current = false;
      void qc.cancelQueries({ queryKey: updateKey, exact: true }).then(() => qc.invalidateQueries({ queryKey: updateKey, exact: true }));
    }
  }, [live, qc]);
  const set = (next: UpdateStatus) => qc.setQueryData(updateKey, next);

  // A run that finishes while this screen is open: say so, and load the new UI by itself.
  const reloadDelay = useSetting("ui.update.reload_delay");
  const lastRun = useRef<{ id?: string; phase?: string }>({});
  useEffect(() => {
    const r = s?.run;
    const prev = lastRun.current;
    lastRun.current = { id: r?.id, phase: r?.phase };
    if (!r || prev.id !== r.id || prev.phase !== "running" || r.phase === "running") return;
    if (r.phase === "done") {
      toast({
        tone: "success",
        title: r.action === "update" ? `Kild ${bareVersion(r.to)} is installed` : `Back on Kild ${bareVersion(r.to)}`,
        description: "Reloading the dashboard that came with it…",
        duration: Infinity,
      });
      // No cleanup: the next poll re-runs this effect, and the reload must still happen.
      setTimeout(() => location.reload(), reloadDelay);
    } else toast({ tone: "danger", title: r.error?.what ?? "The update did not finish", description: r.error?.why });
  }, [s?.run, reloadDelay]);

  const check = () =>
    updates.check().then(set, (e: unknown) => {
      toast({ tone: "danger", title: "Couldn't check for updates", description: errText(e) });
      void q.refetch();
    });

  const apply = async (version?: string) => {
    const v = version ?? s?.latest?.version;
    const ok = await confirm({
      title: `Update Kild to ${v}?`,
      body: "Kild downloads and verifies the release, copies the database, then restarts on the new version. The dashboard is away for a few seconds; your services keep running. If the new version is not healthy, the previous one comes back on its own.",
      confirmLabel: "Update now",
    });
    if (!ok) return;
    setDismissed(undefined);
    try {
      set(await updates.apply(v));
    } catch (e) {
      toast({ tone: "danger", title: "The update did not start", description: errText(e) });
    }
  };

  const rollback = async (restoreDatabase: boolean) => {
    const prev = previousVersion(s);
    const ok = await confirm(
      restoreDatabase
        ? {
            title: `Roll back to ${prev} and restore the database?`,
            body: "The database goes back to the copy taken before the last update: every change made since is lost. The current database is copied aside first.",
            confirmLabel: "Roll back and restore",
            danger: true,
            typeToConfirm: s?.current,
          }
        : {
            title: `Roll back to Kild ${prev}?`,
            body: "The previous binary comes back and the server restarts. Your data stays as it is (the previous version reads it).",
            confirmLabel: "Roll back",
            danger: true,
          },
    );
    if (!ok) return;
    try {
      set(await updates.rollback(restoreDatabase));
    } catch (e) {
      toast({ tone: "danger", title: "The rollback did not start", description: errText(e) });
    }
  };

  const [changelog, setChangelog] = useState(false);
  const menu = useContextMenu(() => menuEntries(s, { check, apply, rollback, changelog: () => setChangelog(true) }));

  if (q.isPending) return <Skeleton className="h-[76px] rounded-none" />;
  if (!s)
    return (
      <div className="flex items-center gap-2 px-4 py-3 text-[13px] text-fg-muted">
        <CircleAlert size={14} className="text-crashed" /> {errText(q.error)}
      </div>
    );

  const prev = previousVersion(s);
  const off = !s.dashboard.enabled ? (s.dashboard.reason?.what ?? "Updates can't start from the dashboard here") : false;
  return (
    <div onContextMenu={menu} className="flex flex-col">
      <div className="flex items-center gap-3 px-4 py-3">
        <div className="flex min-w-0 flex-col gap-0.5">
          <span className="flex items-baseline gap-2">
            <span className="font-display text-[15px] text-fg">Kild</span>
            <span className="font-mono text-[13px] text-fg tabular">{bareVersion(s.current)}</span>
          </span>
          <StatusLine s={s} view={view} reconnecting={reconnecting} />
        </div>
        <span className="flex-1" />
        <Tip content="What changed in this version">
          <Button size="sm" variant="ghost" icon={ScrollText} onClick={() => setChangelog(true)}>
            Changelog
          </Button>
        </Tip>
        <Held k="update.channel">
          <ChannelPicker />
        </Held>
        <Tip content="Check for a newer release now">
          <Button size="sm" icon={RefreshCw} onClick={check} disabled={active(s)}>
            Check now
          </Button>
        </Tip>
      </div>

      <AutoHeight>
        <AnimatePresence initial={false} mode="popLayout">
          {view === "available" && s.latest && (
            <Section key="available">
              <div className="flex items-center gap-2">
                <span className="size-2 rounded-full bg-accent" />
                <span className="text-[13px] text-fg">
                  Kild <span className="font-mono">{s.latest.version}</span> is available
                </span>
                <span className="rounded-full bg-surface-3 px-1.5 text-2xs text-fg-muted">{s.latest.channel}</span>
                <span className="flex-1" />
                <Tip content={off || "Download, verify and install it; rolls back on its own if unhealthy"}>
                  <Button size="sm" variant="primary" icon={Download} disabled={!!off} onClick={() => apply()}>
                    Update now
                  </Button>
                </Tip>
              </div>
              <Notes md={s.latest.notes} url={s.latest.url} />
            </Section>
          )}
          {view === "running" && (
            <Section key="running">
              <Progress s={s} reconnecting={reconnecting} />
            </Section>
          )}
          {view === "failed" && s.run?.error && (
            <Section key="failed">
              <Problem e={s.run.error} onDismiss={() => setDismissed(s.run?.id)} tone={s.run.phase === "rolled_back" ? "warn" : "danger"} />
            </Section>
          )}
        </AnimatePresence>
      </AutoHeight>

      {s.dashboard.reason && !active(s) && (
        <div className="border-t border-line px-4 py-2.5">
          <Problem e={s.dashboard.reason} tone="info" />
        </div>
      )}
      {s.checkError && view !== "running" && (
        <div className="border-t border-line px-4 py-2.5">
          <Problem e={s.checkError} tone="warn" />
        </div>
      )}

      <HistoryList s={s} />
      <ChangelogDialog open={changelog} onClose={() => setChangelog(false)} version={bareVersion(s.current)} />

      <div className="flex items-center gap-3 border-t border-line px-4 py-2 text-2xs text-fg-subtle">
        <Tip content={s.signature === "off" ? "Signatures are not checked (update.signature=off)" : "Every download's SHA256SUMS signature is checked with cosign when available (update.signature)"}>
          <span className="inline-flex items-center gap-1">
            {s.signature === "off" ? <ShieldAlert size={12} /> : <ShieldCheck size={12} />} {s.signature === "require" ? "Signed releases only" : "Checksums verified"}
          </span>
        </Tip>
        <span className="truncate font-mono" title="update.base_url">
          {s.source}
        </span>
        <span className="flex-1" />
        <Tip content={prev ? (off || `Swap back to Kild ${prev}`) : "No previous version on this host yet"}>
          <Button size="xs" variant="ghost" icon={Undo2} disabled={!prev || !!off || active(s)} onClick={() => rollback(false)}>
            Roll back{prev ? ` to ${prev}` : ""}
          </Button>
        </Tip>
      </div>
    </div>
  );
}

/** The running version's release notes, fetched when opened. */
function ChangelogDialog({ open, onClose, version }: { open: boolean; onClose(): void; version: string }) {
  const q = useQuery({ queryKey: [...updateKey, "changelog", version], queryFn: () => updates.changelog(), enabled: open, retry: false, staleTime: Infinity });
  // The notes start with "# Kild <version>", which the dialog title already says.
  const notes = q.data?.notes?.replace(/^#[^\n]*\n+/, "").trim();
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title={`What's new in Kild ${version}`}
      footer={
        q.data?.url && (
          <a href={q.data.url} target="_blank" rel="noreferrer" className="inline-flex items-center gap-1 text-2xs text-fg-subtle hover:text-fg">
            <ExternalLink size={12} /> Release page
          </a>
        )
      }
    >
      {q.isPending ? (
        <div className="flex flex-col gap-2" aria-busy>
          {["w-[72%]", "w-[58%]", "w-[84%]", "w-[64%]"].map((w) => (
            <Skeleton key={w} className={cn("h-4 rounded", w)} />
          ))}
        </div>
      ) : q.isError ? (
        <p role="alert" className="flex items-start gap-2 text-danger">
          <CircleAlert size={14} className="mt-0.5 shrink-0" /> {errText(q.error)}
        </p>
      ) : notes ? (
        <div className="text-fg-muted">
          <Markdown text={notes} />
        </div>
      ) : (
        <p className="text-fg-muted">This release came without notes.</p>
      )}
    </Dialog>
  );
}

function Section({ children }: { children: ReactNode }) {
  const spring = useSpring("gentle");
  return (
    <motion.div
      layout
      initial={{ opacity: 0, y: -6, filter: "blur(2px)" }}
      animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
      exit={{ opacity: 0, y: -4, filter: "blur(2px)" }}
      transition={spring}
      className="flex flex-col gap-2 border-t border-line px-4 py-3"
    >
      {children}
    </motion.div>
  );
}

function StatusLine({ s, view, reconnecting }: { s: UpdateStatus; view: string; reconnecting: boolean }) {
  let content: ReactNode;
  // while the server restarts, the progress below says so; this line keeps saying "Updating…"
  if (view === "running" || reconnecting)
    content = (
      <>
        <SpinnerClassic size={12} className="text-building" /> {s.pending ? "Waiting for the updater to start…" : s.run?.action === "rollback" ? "Rolling back…" : "Updating…"}
      </>
    );
  else if (view === "uptodate" || (view === "failed" && !s.available))
    content = (
      <>
        <Check size={12} className="text-live" /> Up to date{s.checkedAt ? ` · checked ${ago(s.checkedAt)}` : ""}
        {s.nextCheck ? ` · next ${ago(s.nextCheck).replace(/ ago$/, "")}` : ""}
      </>
    );
  else if (view === "available") content = <>A newer release is ready{s.checkedAt ? ` · checked ${ago(s.checkedAt)}` : ""}</>;
  else content = <>{s.checkEnabled ? "Not checked yet" : "Automatic checks are off (update.check.enabled)"}</>;
  return <span className="flex h-4 items-center gap-1.5 text-2xs text-fg-subtle tabular">{content}</span>;
}

function ChannelPicker() {
  const r = useResolvedSetting("update.channel");
  const value = (r?.value as Channel | undefined) ?? "stable";
  return (
    <Segmented<Channel>
      size="sm"
      aria-label="Release channel"
      value={value}
      onChange={(v) => void writeSetting("update.channel", v)}
      items={[
        { value: "stable", label: "Stable", title: "Tested releases" },
        { value: "beta", label: "Beta", title: "Release candidates, or stable when newer" },
        { value: "nightly", label: "Nightly", title: "Every build. Not for production" },
      ]}
    />
  );
}

function Notes({ md, url }: { md?: string; url?: string }) {
  const n = useSetting("ui.update.notes_lines");
  const [all, setAll] = useState(false);
  const { lines, more } = notesPreview(md, all ? 10_000 : n);
  if (!lines.length) return null;
  return (
    <div className="flex flex-col gap-1 rounded-md bg-surface-2 px-3 py-2 text-[13px] text-fg-muted">
      {lines.map((l, i) => (
        <span key={i} className={cn(i === 0 && "text-fg")}>
          {l}
        </span>
      ))}
      <span className="flex gap-3 pt-0.5 text-2xs">
        {more && (
          <button type="button" className="inline-flex items-center gap-1 text-fg-subtle hover:text-fg" onClick={() => setAll(true)}>
            <ChevronDown size={12} /> Show all
          </button>
        )}
        {url && (
          <a href={url} target="_blank" rel="noreferrer" className="inline-flex items-center gap-1 text-fg-subtle hover:text-fg">
            <ExternalLink size={12} /> Release page
          </a>
        )}
      </span>
    </div>
  );
}

function Progress({ s, reconnecting }: { s: UpdateStatus; reconnecting: boolean }) {
  const spring = useSpring("snappy");
  const r = s.run?.phase === "running" ? s.run : undefined;
  const at = r ? stepIndex(r.step) : -1;
  const p = progressOf(r);
  const last = r?.log.at(-1);
  return (
    <div className="flex flex-col gap-2">
      <ol className="relative flex h-9 items-start" aria-label="Update progress">
        {STEPS.map((st, i) => {
          const done = i < at;
          const cur = i === at;
          return (
            <li key={st.step} className="relative flex flex-1 flex-col items-center gap-1" aria-current={cur ? "step" : undefined}>
              {i > 0 && <span className={cn("absolute top-[7px] right-1/2 h-px w-full", done || cur ? "bg-live/60" : "bg-line")} />}
              <span className="relative grid size-4 place-items-center">
                {cur && <motion.span layoutId="update-step" transition={spring} className="absolute inset-0 rounded-full bg-accent/25" />}
                <span className={cn("size-2 rounded-full transition-colors duration-200", done ? "bg-live" : cur ? "bg-accent" : "bg-fg-faint")} />
              </span>
              <span className={cn("text-2xs", cur ? "text-fg" : done ? "text-fg-muted" : "text-fg-subtle")}>{st.label}</span>
            </li>
          );
        })}
      </ol>
      <div className="h-1 overflow-hidden rounded-full bg-surface-3">
        <motion.div
          className="h-full origin-left rounded-full bg-accent"
          initial={false}
          animate={{ scaleX: p ?? (at < 0 ? 0 : (at + 0.5) / STEPS.length) }}
          transition={spring}
        />
      </div>
      <span className="flex h-4 items-center gap-1.5 truncate font-mono text-2xs text-fg-subtle">
        {reconnecting ? (
          <>
            <SpinnerAtom size={11} className="shrink-0" />
            {/* Trimmed to cap height so the mono text centres on the spinner (the font sits high in its line box). */}
            <span className="truncate [text-box:trim-both_cap_alphabetic]">The server is restarting on the new version</span>
          </>
        ) : (
          (last?.msg ?? (s.pending ? `Handed to ${s.dashboard.unit ?? "the updater"}…` : ""))
        )}
      </span>
    </div>
  );
}

function Problem({ e, tone, onDismiss }: { e: UpdateError; tone: "danger" | "warn" | "info"; onDismiss?: () => void }) {
  const cmd = commandOf(e.fix);
  return (
    <div className="flex items-start gap-2 text-[13px]">
      <CircleAlert size={14} className={cn("mt-0.5 shrink-0", tone === "danger" ? "text-crashed" : tone === "warn" ? "text-warning" : "text-fg-subtle")} />
      <div className="flex min-w-0 flex-1 flex-col gap-0.5">
        <span className="text-fg">{e.what}</span>
        {e.why && <span className="text-fg-muted">{e.why}</span>}
        {e.fix && <span className="text-fg-muted">{e.fix}</span>}
        {cmd && (
          <span className="mt-1 flex items-center gap-1">
            <code className="truncate rounded-xs bg-surface-2 px-1.5 py-0.5 font-mono text-2xs text-fg">{cmd}</code>
            <Button size="icon-sm" variant="ghost" aria-label="Copy command" onClick={() => copy(cmd, "Command")}>
              <Copy />
            </Button>
          </span>
        )}
      </div>
      {onDismiss && (
        <Button size="xs" variant="ghost" onClick={onDismiss}>
          Dismiss
        </Button>
      )}
    </div>
  );
}

function HistoryList({ s }: { s: UpdateStatus }) {
  const n = useSetting("ui.update.history");
  const items = s.history.slice(0, n);
  if (!items.length) return null;
  return (
    <ul className="flex flex-col border-t border-line py-1">
      {items.map((h) => (
        <li key={h.id} className="flex h-7 items-center gap-2 px-4 text-2xs text-fg-subtle">
          {h.action === "rollback" ? <RotateCcw size={12} /> : <History size={12} />}
          <span className="font-mono text-fg-muted tabular">
            {bareVersion(h.from)} → {bareVersion(h.to)}
          </span>
          <span className={cn(h.phase === "done" ? "text-live" : h.phase === "rolled_back" ? "text-warning" : "text-crashed")}>
            {h.phase === "done" ? (h.action === "rollback" ? "rolled back" : "installed") : h.phase === "rolled_back" ? "failed, rolled back" : "failed"}
          </span>
          {h.error && (
            <Tip content={[h.error.what, h.error.why].filter(Boolean).join(": ")}>
              <Truncated>{h.error.what}</Truncated>
            </Tip>
          )}
          <span className="flex-1" />
          <span className="tabular">{ago(h.finishedAt ?? h.startedAt)}</span>
        </li>
      ))}
    </ul>
  );
}

function menuEntries(
  s: UpdateStatus | undefined,
  a: { check(): void; apply(v?: string): void; rollback(db: boolean): void; changelog(): void },
): MenuEntry[] {
  const off = s && !s.dashboard.enabled ? (s.dashboard.reason?.what ?? "Not available here") : false;
  const busy = active(s) ? "An update is running" : false;
  const prev = previousVersion(s);
  return [
    { kind: "item", label: "Check for updates", icon: RefreshCw, disabled: busy, onSelect: a.check },
    { kind: "item", label: "Show changelog", icon: ScrollText, onSelect: a.changelog },
    {
      kind: "item",
      label: s?.available && s.latest ? `Update to ${s.latest.version}` : "Update",
      icon: Download,
      disabled: busy || off || (s?.available ? false : "Already up to date"),
      onSelect: () => a.apply(),
    },
    { kind: "item", label: prev ? `Roll back to ${prev}` : "Roll back", icon: Undo2, danger: true, disabled: busy || off || (prev ? false : "No previous version"), onSelect: () => a.rollback(false) },
    {
      kind: "item",
      label: "Roll back and restore database…",
      icon: RotateCcw,
      danger: true,
      disabled: busy || off || (prev ? false : "No previous version"),
      onSelect: () => a.rollback(true),
    },
    { kind: "separator" },
    {
      kind: "submenu",
      label: "Channel",
      items: (["stable", "beta", "nightly"] as const).map((c) => ({
        kind: "item" as const,
        label: c[0]!.toUpperCase() + c.slice(1),
        checked: s?.channel === c,
        onSelect: () => void writeSetting("update.channel", c),
      })),
    },
    { kind: "separator" },
    { kind: "item", label: "Copy version", icon: Copy, onSelect: () => void copy(bareVersion(s?.current ?? ""), "Version") },
    {
      kind: "item",
      label: "Copy digest",
      icon: Fingerprint,
      disabled: digestOf(s?.current) ? false : "This build has no commit digest",
      onSelect: () => void copy(digestOf(s?.current) ?? "", "Digest"),
    },
    { kind: "item", label: "Copy update command", icon: Copy, onSelect: () => void copy("sudo kild update", "Command") },
    {
      kind: "item",
      label: "Copy release notes",
      icon: Copy,
      disabled: s?.latest?.notes ? false : "No release notes",
      onSelect: () => void copy(s?.latest?.notes ?? "", "Release notes"),
    },
    {
      kind: "item",
      label: "Open release page",
      icon: ExternalLink,
      disabled: s?.latest?.url ? false : "No release page",
      onSelect: () => window.open(s?.latest?.url, "_blank", "noreferrer"),
    },
  ];
}
