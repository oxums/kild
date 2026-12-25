// The backups surface of one resource, a sheet over whatever is open: a
// health strip (last good backup, next run, restore test, stored), then
// Timeline, Policy and Restores. "Back up now" is the primary action, with an
// optional note. Opened from the volume panel, the volume tab and database
// node menus, and the palette. Without a resource it asks which one.
import { useQuery } from "@tanstack/react-query";
import { ArchiveRestore, DatabaseBackup, MessageSquarePlus, Settings2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { envQuery } from "@/api/queries";
import { router } from "@/app/router";
import { NodeIcon } from "@/canvas/NodeIcon";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { Input } from "@/ui/input";
import { Tabs } from "@/ui/tabs";
import { Tip, Truncated } from "@/ui/tooltip";
import { useBackupsLive } from "./live";
import { backupable, explainSchedule, isStale, METHOD_LABEL, restoreOpen, restoreTone, stepsOf, STEP_LABEL, subjectOf, testRunning, until, type Subject } from "./logic";
import * as ops from "./ops";
import { ProblemCard, StateDot, useNow } from "./parts";
import { PitrSection } from "./pitr/PitrSection";
import { PolicyEditor } from "./PolicyEditor";
import { usePolicy, useRestores, useTimeline } from "./queries";
import { openRestore, setBackupsUi, type SheetTab } from "./store";
import { Timeline } from "./Timeline";

export function BackupsSheet({ envId, subject, tab, focus, open }: { envId: string; subject?: Subject; tab: SheetTab; focus?: string; open: boolean }) {
  useBackupsLive(envId);
  const close = () => setBackupsUi({ sheet: null });
  const setTab = (t: SheetTab) => setBackupsUi({ sheet: { envId, subject, tab: t } });
  const view = useQuery(envQuery(envId)).data;
  const res = subject && view?.resources.find((r) => r.id === subject.resourceId);
  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && close()}
      title={
        <span className="flex items-center gap-2">
          {res ? <NodeIcon icon={res.icon} name={res.name} size={18} /> : <DatabaseBackup size={18} className="text-fg-muted" />}
          {subject ? `Backups of ${subject.name}` : "Backups"}
        </span>
      }
      description={subject ? <SubjectLine subject={subject} /> : "Pick what to back up or restore."}
    >
      {subject ? (
        <BackupsBody subject={subject} tab={tab} focus={focus} onTab={setTab} />
      ) : (
        <div className="flex flex-col gap-1 pt-1">
          {backupable(view).map((r) => (
            <button
              key={r.id}
              type="button"
              onClick={() => setBackupsUi({ sheet: { envId, subject: subjectOf(view, r.id), tab } })}
              className="k-ring flex h-10 items-center gap-2.5 rounded-md px-2.5 text-left text-[13px] transition-[background-color,scale] duration-150 hover:bg-tint/[0.04] active:scale-[0.99]"
            >
              <NodeIcon icon={r.icon} name={r.name} size={18} />
              <span className="flex-1 truncate">{r.name}</span>
              <span className="font-mono text-2xs text-fg-subtle">{r.kind}</span>
            </button>
          ))}
          {!backupable(view).length && <p className="py-8 text-center text-xs text-fg-subtle">Nothing in this environment keeps data yet. Add a database or a volume first.</p>}
        </div>
      )}
    </Sheet>
  );
}

function SubjectLine({ subject }: { subject: Subject }) {
  const p = usePolicy(subject.envId, subject.resourceId).data;
  const sched = p?.enabled ? explainSchedule(p.schedule, p.timezone) : null;
  return (
    <span className="block h-5 truncate">
      {subject.viaVolume ? `${subject.viaVolume.name} is backed up through ${subject.name}'s database tools. ` : ""}
      {p ? `${METHOD_LABEL[p.method === "auto" ? (p.detected?.method ?? "auto") : p.method]}${p.detected?.engine ? ` of ${p.detected.engine}` : ""} · ${sched?.ok ? sched.text : "no schedule"}` : ""}
    </span>
  );
}

/** What the sheet shows for one resource; also the Backups tab of a machine (vm/BackupsTab.tsx). */
export function BackupsBody({ subject, tab, focus, onTab }: { subject: Subject; tab: SheetTab; focus?: string; onTab(t: SheetTab): void }) {
  const [note, setNote] = useState<string | null>(null);
  const snappy = useSpring("snappy");
  const restores = useRestores(subject.envId).data?.filter((r) => r.targetResourceId === subject.resourceId || r.sourceResourceId === subject.resourceId);
  const open = restores?.filter(restoreOpen).length ?? 0;
  const go = async () => {
    const n = note ?? "";
    setNote(null);
    await ops.backUpNow(subject, n.trim());
    onTab("timeline");
  };
  return (
    <div className="flex flex-col gap-3">
      <Health subject={subject} />
      <div className="flex items-center gap-2">
        <Button variant="primary" icon={DatabaseBackup} onClick={go}>
          Back up now
        </Button>
        <IconButton label={note === null ? "Add a note" : "No note"} icon={MessageSquarePlus} aria-pressed={note !== null} onClick={() => setNote((n) => (n === null ? "" : null))} />
        <span className="flex-1" />
        <Button icon={ArchiveRestore} onClick={() => openRestore(subject.envId, subject)}>
          Restore…
        </Button>
        <Tip content="Destinations, all policies, exports">
          <IconButton label="Backup settings" icon={Settings2} onClick={() => (setBackupsUi({ sheet: null }), void router.navigate({ to: "/settings/backups" }))} />
        </Tip>
      </div>
      <AnimatePresence initial={false}>
        {note !== null && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={snappy} className="-mt-1 overflow-hidden">
            <Input
              autoFocus
              placeholder="Note, e.g. Before the v2 migration (Enter backs up)"
              value={note}
              maxLength={200}
              onChange={(e) => setNote(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") void go();
                if (e.key === "Escape") {
                  e.preventDefault();
                  setNote(null);
                }
              }}
            />
          </motion.div>
        )}
      </AnimatePresence>
      <Tabs<SheetTab>
        aria-label="Backups view"
        value={tab}
        onChange={onTab}
        items={[
          { value: "timeline", label: "Timeline" },
          { value: "policy", label: "Policy" },
          { value: "restores", label: open ? `Restores (${open})` : "Restores" },
        ]}
      />
      {tab === "timeline" && (
        <>
          <PitrSection key={subject.resourceId} subject={subject} />
          <Timeline subject={subject} focus={focus} />
        </>
      )}
      {tab === "policy" && <PolicyEditor subject={subject} />}
      {tab === "restores" && <RestoreList subject={subject} />}
    </div>
  );
}

/** Four numbers, fixed width, so nothing moves as they load or change. */
function Health({ subject }: { subject: Subject }) {
  const p = usePolicy(subject.envId, subject.resourceId).data;
  const t = useTimeline(subject.envId, subject.resourceId).data;
  const staleMs = useSetting("ui.backups.stale_after");
  const now = useNow();
  // Base backups belong to point-in-time recovery, which counts them itself: alone they are no backup to go back to.
  const items = t?.pages.flatMap((x) => x.items).filter((b) => b.method !== "base") ?? [];
  const good = items.find((b) => b.state === "succeeded");
  const test = items.find((b) => b.restoreTest && !testRunning(b.restoreTest))?.restoreTest;
  const stored = items.reduce((n, b) => n + (b.state === "succeeded" ? b.storedBytes : 0), 0);
  const stale = !!t && !!p?.enabled && isStale(good?.createdAt, staleMs, now);
  const cell = "flex min-w-0 flex-col gap-0.5 px-3 py-2";
  return (
    <div className="grid grid-cols-4 divide-x divide-line rounded-lg bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]">
      <div className={cell}>
        <span className="text-2xs text-fg-subtle">Last good</span>
        <span className={cn("h-4 truncate font-mono text-xs tabular", stale ? "text-warning" : "text-fg")}>{t ? (good ? ago(good.createdAt) : "never") : ""}</span>
      </div>
      <div className={cell}>
        <span className="text-2xs text-fg-subtle">Next</span>
        <span className="h-4 truncate font-mono text-xs text-fg tabular">{p ? (p.enabled && p.nextRunAt ? until(Date.parse(p.nextRunAt) - now) : "off") : ""}</span>
      </div>
      <div className={cell}>
        <span className="text-2xs text-fg-subtle">Restore test</span>
        <span className={cn("h-4 truncate font-mono text-xs tabular", test ? (test.state === "passed" ? "text-live" : "text-crashed") : "text-fg-subtle")}>{t ? (test ? `${test.state === "passed" ? "✓" : "✗"} ${ago(test.at)}` : p?.restoreTest.enabled ? "pending" : "off") : ""}</span>
      </div>
      <div className={cell}>
        <span className="text-2xs text-fg-subtle">Stored</span>
        <span className="h-4 truncate font-mono text-xs text-fg tabular">{t ? bytes(stored) : ""}</span>
      </div>
    </div>
  );
}

function RestoreList({ subject }: { subject: Subject }) {
  const q = useRestores(subject.envId);
  const list = q.data?.filter((r) => r.targetResourceId === subject.resourceId || r.sourceResourceId === subject.resourceId) ?? [];
  if (q.isError) return <ProblemCard problem={{ code: "load", what: "Couldn't load restores", why: q.error.message, fix: "Check the connection and try again." }} />;
  if (!list.length) return <p className="py-10 text-center text-xs text-fg-subtle">No restores of {subject.name} yet. Restores start from a backup in the timeline.</p>;
  return (
    <ul className="flex flex-col gap-1 pb-4">
      {list.map((r) => {
        const cur = stepsOf(r).find((s) => s.state === "running" || s.state === "failed");
        return (
          <li key={r.id}>
            <button type="button" onClick={() => openRestore(r.targetEnvironmentId, subject, r.backupId, r.id)} className="k-ring flex h-11 w-full items-center gap-2.5 rounded-md px-2.5 text-left transition-[background-color,scale] duration-150 hover:bg-tint/[0.04] active:scale-[0.99]">
              <StateDot tone={restoreTone[r.state]} />
              <span className="min-w-0 flex-1 truncate text-[13px]">
                Into <span className="text-fg">{r.targetResourceName}</span>
                {r.targetEnvironmentId !== subject.envId && <span className="text-fg-subtle"> (other environment)</span>}
              </span>
              <Truncated className="text-2xs text-fg-subtle">{r.state === "failed" ? (r.error?.what ?? "failed") : cur ? (STEP_LABEL[cur.name] ?? cur.name) : r.state}</Truncated>
              <span className="w-14 text-right font-mono text-2xs text-fg-subtle tabular">{ago(r.updatedAt)}</span>
            </button>
          </li>
        );
      })}
    </ul>
  );
}
