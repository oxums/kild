// A volume's snapshots in its panel (docs/24-p2-storage.md "Volume snapshots"):
// newest first, take one (dated, or named), restore (staged: into a new volume
// or replacing the attached one), clone, delete (typed confirmation). Rows have
// a fixed height and the list reserves it while loading, so nothing shifts.
// When the volume driver can't snapshot, the reason and the fix are shown and
// the actions stay visible, disabled with that reason.
import { useQuery } from "@tanstack/react-query";
import { Camera, Copy, CopyPlus, History, Info, MoreHorizontal, PenLine, RefreshCw, RotateCcw, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type MouseEvent } from "react";
import { envQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { volumeIn } from "@/canvas/attach";
import * as canvasOps from "@/canvas/ops";
import { setLifeUi } from "@/envs/life/store";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { Field, Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Hold, Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { useSnapshotCapability, useSnapshots } from "../queries";
import type { Snapshot, SnapshotReason } from "../types";
import { commandIn, proseOf } from "./logic";
import { cloneSnapshot, deleteSnapshot, fresh, restoreSnapshot, takeSnapshot } from "./ops";

const ROW = 40;

const reasonChip: Record<SnapshotReason, { label: string; cls: string }> = {
  manual: { label: "manual", cls: "bg-accent/12 text-accent" },
  backup: { label: "backup", cls: "bg-live/12 text-live" },
  "pre-restore": { label: "pre-restore", cls: "bg-warning/12 text-warning" },
  "pre-update": { label: "pre-update", cls: "bg-warning/12 text-warning" },
  point: { label: "point in time", cls: "bg-tint/[0.07] text-fg-muted" },
};

/** notDeployed: the volume has no data on disk yet, so there is nothing to snapshot (and no list to load). */
export function SnapshotsSection({ envId, volumeId, notDeployed }: { envId: string; volumeId: string; notDeployed?: boolean }) {
  const list = useSnapshots(envId, volumeId, !notDeployed);
  const capability = useSnapshotCapability(envId, volumeId);
  const cap = capability.data;
  const owner = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => volumeIn(v, volumeId)?.owner?.name }).data;
  const spring = useSpring("bouncy");
  const snappy = useSpring("snappy");
  const [naming, setNaming] = useState(false);
  const [name, setName] = useState("");
  const [target, setTarget] = useState<Snapshot | null>(null);
  const [restoreOpen, setRestoreOpen] = useState(false);

  const off = cap && !cap.supported ? (cap.reason ?? "This volume's driver can't take snapshots") : false;
  const waiting = notDeployed && !off ? `Nothing to snapshot yet: the volume is created when ${owner ?? "its service"} is first deployed.` : false;
  const take = async () => {
    await takeSnapshot(envId, volumeId, name);
    setName("");
    setNaming(false);
  };

  const entries = (s: Snapshot): MenuEntry[] => [
    { kind: "item", label: "Restore…", icon: RotateCcw, disabled: off, onSelect: () => (setTarget(s), setRestoreOpen(true)) },
    { kind: "item", label: "Clone to new volume", icon: CopyPlus, disabled: off, onSelect: () => void cloneSnapshot(envId, volumeId, s) },
    { kind: "separator" },
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => canvasOps.copyText(s.name, "snapshot name") },
    ...(s.reason === "point" ? [{ kind: "item" as const, label: "Points in time…", icon: History, onSelect: () => setLifeUi({ history: { envId, list: "points" } }) }] : []),
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: s.reason === "point" ? "It is part of a point in time: delete that" : false, onSelect: () => void deleteSnapshot(envId, volumeId, s) },
  ];

  const items = list.data ?? [];
  const cmd = commandIn(cap?.fix);

  return (
    <div className="flex flex-col gap-1.5">
      <div className="flex h-7 items-center justify-between gap-2">
        <span className="text-xs font-medium text-fg-muted">
          Snapshots <span className="font-mono text-fg-subtle tabular">{list.data ? items.length : ""}</span>
        </span>
        <div className="flex items-center gap-1">
          <IconButton label="Take with a name…" icon={PenLine} size="icon-sm" disabled={!!off || !!waiting} aria-expanded={naming} onClick={() => setNaming((n) => !n)} />
          <Tip content={off || waiting || "A dated snapshot, right now"}>
            <span className="inline-flex">
              <Button size="sm" icon={Camera} disabled={!!off || !!waiting} onClick={take}>
                Take snapshot
              </Button>
            </span>
          </Tip>
        </div>
      </div>

      <AnimatePresence initial={false}>
        {naming && !off && !waiting && (
          <motion.div key="name" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={snappy} className="overflow-hidden">
            <div className="flex items-start gap-2 pb-1">
              <Input
                autoFocus
                mono
                spellCheck={false}
                autoComplete="off"
                aria-label="Snapshot name"
                placeholder="before-upgrade"
                value={name}
                className="flex-1"
                onChange={(e) => setName(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") void take();
                  if (e.key === "Escape") {
                    e.stopPropagation();
                    setNaming(false);
                  }
                }}
              />
              <Button onClick={take}>Take</Button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      {capability.isLoading && <Hold />}
      {off && (
        <div className="flex gap-2 rounded-lg bg-surface p-3 text-xs text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
          <Info size={13} aria-hidden className="mt-px shrink-0 text-fg-subtle" />
          <div className="min-w-0 flex-1">
            <p className="text-pretty text-fg">{cap?.reason}</p>
            {cap?.fix && <p className="mt-1 text-pretty">{proseOf(cap.fix, cmd)}</p>}
            {cmd && (
              <div className="mt-2 flex items-center gap-1 rounded-sm bg-surface-2 py-0.5 pr-0.5 pl-2 font-mono text-2xs text-fg">
                <span className="min-w-0 flex-1 truncate">{cmd}</span>
                <CopyButton text={cmd} what="command" />
              </div>
            )}
          </div>
        </div>
      )}

      {/* The driver notice above already says why: no list, and no "couldn't load" under it. */}
      {!off && (
        <div className="overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
          {waiting ? (
            <div className="flex items-center px-3 text-xs text-fg-subtle" style={{ height: ROW }}>
              <span className="min-w-0 truncate" title={waiting}>
                Snapshots start once {owner ?? "its service"} is deployed.
              </span>
            </div>
          ) : list.isPending ? (
            [0, 1, 2].map((i) => (
              <div key={i} className="flex items-center gap-3 border-line px-3 not-last:border-b" style={{ height: ROW }}>
                <Skeleton className="h-3 w-28" />
                <Skeleton className="h-3 w-12" />
                <Skeleton className="ml-auto h-3 w-16" />
              </div>
            ))
          ) : list.isError ? (
            <div className="flex items-center gap-2 px-3 text-xs text-fg-muted" style={{ height: ROW }}>
              <span className="min-w-0 flex-1 truncate">Couldn't load snapshots{list.error instanceof Error ? `: ${list.error.message}` : ""}</span>
              <Button size="xs" variant="ghost" icon={RefreshCw} onClick={() => list.refetch()}>
                Retry
              </Button>
            </div>
          ) : !items.length ? (
            <div className="flex items-center px-3 text-xs text-fg-subtle" style={{ height: ROW }}>
              No snapshots yet. Take one before a risky change.
            </div>
          ) : (
            <AnimatePresence initial={false}>
              {items.map((s) => (
                <motion.div
                  key={s.id}
                  initial={fresh.has(s.id) ? { height: 0, opacity: 0 } : false}
                  animate={{ height: ROW, opacity: 1 }}
                  exit={{ height: 0, opacity: 0, transition: { duration: 0.16 } }}
                  transition={spring}
                  className="overflow-hidden border-line not-last:border-b"
                >
                  <Row s={s} entries={entries(s)} onMenu={(e) => openContextMenu(e, entries(s))} />
                </motion.div>
              ))}
            </AnimatePresence>
          )}
        </div>
      )}

      <RestoreDialog
        envId={envId}
        volumeId={volumeId}
        snapshot={target}
        owner={owner}
        open={restoreOpen}
        onOpenChange={setRestoreOpen}
      />
    </div>
  );
}

function Row({ s, entries, onMenu }: { s: Snapshot; entries: MenuEntry[]; onMenu(e: MouseEvent): void }) {
  const chip = reasonChip[s.reason] ?? reasonChip.manual;
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the context menu mirrors the row's "…" button
    <div className="group/snap flex items-center gap-2.5 pr-1 pl-3 text-xs" style={{ height: ROW }} onContextMenu={onMenu}>
      <span className="min-w-0 flex-1 truncate font-mono text-fg" title={s.name}>
        {s.name}
      </span>
      <span className={cn("shrink-0 rounded-full px-1.5 py-px text-2xs font-medium", chip.cls)}>{chip.label}</span>
      <Tip content={`${new Date(s.createdAt).toLocaleString()}${s.createdBy ? ` · ${s.createdBy}` : ""}`}>
        <span className="w-14 shrink-0 text-right text-fg-subtle tabular">{ago(s.createdAt)}</span>
      </Tip>
      <Tip content={s.exclusiveBytes !== undefined ? `${bytes(s.exclusiveBytes, 1)} held only by this snapshot` : "Data the volume held when it was taken"}>
        <span className="w-12 shrink-0 text-right font-mono text-fg-muted tabular">{bytes(s.sizeBytes)}</span>
      </Tip>
      <DropdownMenu align="end" entries={entries} trigger={<IconButton label={`Actions for ${s.name}`} icon={MoreHorizontal} size="icon-sm" />} />
    </div>
  );
}

function RestoreDialog({
  envId,
  volumeId,
  snapshot,
  owner,
  open,
  onOpenChange,
}: {
  envId: string;
  volumeId: string;
  snapshot: Snapshot | null;
  owner?: string;
  open: boolean;
  onOpenChange(o: boolean): void;
}) {
  const [mode, setMode] = useState<"new" | "replace">("new");
  const [name, setName] = useState("");
  const [error, setError] = useState<string | undefined>();
  const vol = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => volumeIn(v, volumeId)?.volume }).data;
  // Each opening starts fresh (adjusting state while rendering, like the Add dialog).
  const [was, setWas] = useState(open);
  if (open !== was) {
    setWas(open);
    if (open) {
      setMode(owner ? "replace" : "new");
      setName("");
      setError(undefined);
    }
  }
  if (!snapshot) return null;
  const submit = async () => {
    const err = await restoreSnapshot(envId, volumeId, snapshot, mode, name);
    if (err) return setError(err);
    onOpenChange(false);
  };
  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title={`Restore ${snapshot.name}`}
      description={`Taken ${ago(snapshot.createdAt)}, ${bytes(snapshot.sizeBytes)}.`}
      footer={
        <>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button variant="primary" icon={RotateCcw} onClick={submit}>
            Stage restore
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        <Segmented
          aria-label="Restore into"
          value={mode}
          onChange={(m) => (setMode(m), setError(undefined))}
          items={[
            { value: "new", label: "Into a new volume" },
            { value: "replace", label: "Replace the attached volume", disabled: owner ? undefined : `${vol?.name ?? "This volume"} isn't attached to a service: there is nothing to replace.` },
          ]}
        />
        <p className="text-pretty text-fg-muted">
          {mode === "replace" && owner
            ? `A new volume with the snapshot's data is staged, and ${owner}'s mount at ${vol?.mountPath ?? "its path"} moves to it. ${vol?.name ?? "The old volume"} and this snapshot stay, so you can switch back.`
            : `A new, unattached volume with the snapshot's data is staged next to ${vol?.name ?? "this one"}. Attach it where you need it.`}{" "}
          It is staged in your draft: nothing changes until you deploy.
        </p>
        <Field label="New volume name" htmlFor="k-snap-restore-name" error={error} hint={error ? undefined : "Leave empty for a name from the volume and the snapshot."}>
          <Input
            id="k-snap-restore-name"
            mono
            spellCheck={false}
            autoComplete="off"
            placeholder={`${vol?.name ?? "volume"}-${snapshot.name}`}
            value={name}
            onChange={(e) => (setName(e.target.value), setError(undefined))}
            onKeyDown={(e) => e.key === "Enter" && void submit()}
          />
        </Field>
      </div>
    </Dialog>
  );
}
