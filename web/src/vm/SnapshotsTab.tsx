// The machine's snapshots, newest first: take one (the name is optional), go
// back to one (typed name, says what is lost), delete one. Each says whether
// its disk was still for that moment. They live on the machine's own disk,
// which the tab says, with the way to the backups that do not.
import { Archive, Camera, Check, HardDrive, MoreHorizontal, PlugZap } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { ProblemCard, useNow } from "@/backups/parts";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import type { VmSnapshotView } from "./api";
import { awayWhy, cannot, CLEAN, snapshotTitle } from "./logic";
import { snapshotMenu } from "./menus";
import { openVM, restoreSnapshot, snapshotWhen, takeSnapshot } from "./ops";
import { Quiet } from "./parts";
import { useMachine } from "./queries";
import { askSnapshot, useSnapshotDialog } from "./store";

export function SnapshotsTab({ envId, id }: { envId: string; id: string }) {
  const { q, v, m, pending } = useMachine(envId, id);
  const now = useNow();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const wait = cannot("snapshot", m, pending);
  const list = [...(v?.snapshots ?? [])].sort((a, b) => b.createdAt.localeCompare(a.createdAt));
  const taking = pending === "snapshot";

  if (m.state === "none") return <EmptyState icon={Camera} title="Nothing to keep yet" body="A snapshot keeps the machine's disk as it is now, so you can go back to it. Deploy the machine first." />;
  if (q.isPending)
    return (
      <div className="flex flex-col gap-2" aria-busy aria-label="Loading">
        {[0, 1, 2].map((i) => (
          <Skeleton key={i} className="h-12 w-full" />
        ))}
      </div>
    );
  if (m.state === "unknown" && !m.hung && !list.length) return <ProblemCard problem={{ code: "away", what: "Couldn't read the snapshots", why: `Those that were taken are on the machine's disk as before. ${awayWhy(v)}`, fix: "" }} actions={<Button size="sm" onClick={() => q.refetch()}>Try again</Button>} />;
  if (q.isError && !v) return <ProblemCard problem={{ code: "load", what: "Couldn't read the snapshots", why: q.error.message, fix: (q.error as { detail?: string }).detail || "Check the connection and try again." }} actions={<Button size="sm" onClick={() => q.refetch()}>Try again</Button>} />;

  return (
    <div className="flex flex-col gap-3">
      {list.length === 0 && !taking ? (
        <EmptyState
          icon={Camera}
          title="No snapshots yet"
          body="A snapshot keeps the disk as it is now, so you can go back: before an upgrade, for example. The machine runs on while it is taken."
          action={
            <Button variant="primary" icon={Camera} disabled={!!wait} title={wait || undefined} onClick={() => askSnapshot(id)}>
              Take the first one
            </Button>
          }
        />
      ) : (
        <>
          <div className="flex h-8 items-center gap-2">
            <span className="flex-1 text-xs text-fg-subtle tabular">
              {list.length} {list.length === 1 ? "snapshot" : "snapshots"}
            </span>
            <Button variant="primary" icon={Camera} disabled={!!wait} title={wait || undefined} onClick={() => askSnapshot(id)}>
              Take a snapshot
            </Button>
          </div>
          <ul className="flex flex-col gap-1">
            <AnimatePresence initial={false}>
              {taking && (
                <motion.li key="taking" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
                  {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a row of the list while it is made */}
                  <div role="status" className="flex h-12 items-center gap-2.5 px-2.5 text-[13px] text-fg-muted">
                    <span className="grid size-7 place-items-center">
                      <SpinnerClassic size={14} />
                    </span>
                    Taking a snapshot…
                  </div>
                </motion.li>
              )}
              {list.map((s) => (
                <motion.li key={s.name} initial={{ height: 0, opacity: 0, scale: reduce ? 1 : 0.98 }} animate={{ height: "auto", opacity: 1, scale: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring}>
                  <Row envId={envId} id={id} s={s} now={now} wait={wait} />
                </motion.li>
              ))}
            </AnimatePresence>
          </ul>
        </>
      )}
      <Quiet icon={HardDrive}>
        Snapshots are on the same disk as the machine: if that disk breaks, they are gone too.{" "}
        <button type="button" onClick={() => openVM(id, "backups")} className="k-ring rounded-[3px] text-accent underline-offset-2 hover:underline">
          Set up backups
        </button>
      </Quiet>
    </div>
  );
}

function Row({ envId, id, s, now, wait }: { envId: string; id: string; s: VmSnapshotView; now: number; wait: string | false }) {
  const menu = () => snapshotMenu(envId, id, s, wait);
  const onContextMenu = useContextMenu(menu);
  const title = snapshotTitle(s.name);
  const c = s.clean ? CLEAN.yes : CLEAN.no;
  const Icon = s.clean ? Check : PlugZap;
  return (
    <div onContextMenu={onContextMenu} className="group/snap flex h-12 items-center gap-2.5 rounded-md px-2.5 transition-colors duration-150 hover:bg-tint/[0.04] focus-within:bg-tint/[0.04]">
      <Tip content={`${c.label}. ${c.tip}`}>
        {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- its tooltip says what the mark means */}
        <span tabIndex={0} aria-label={`${c.label}. ${c.tip}`} className={cn("k-ring grid size-7 shrink-0 place-items-center rounded-full", s.clean ? "bg-live/10 text-live" : "bg-warning/10 text-warning")}>
          <Icon size={13} strokeWidth={2.2} aria-hidden />
        </span>
      </Tip>
      <div className="min-w-0 flex-1">
        <div className="truncate text-[13px] leading-5 text-fg" title={s.name}>
          {title || snapshotWhen(s)}
        </div>
        <div className="flex items-center gap-1 truncate text-2xs leading-4 text-fg-subtle tabular">
          <span className="truncate">
            {c.label} · <span title={snapshotWhen(s)}>{ago(s.createdAt, now)}</span>
            {s.sizeBytes > 0 && ` · ${bytes(s.sizeBytes)}`}
          </span>
        </div>
      </div>
      <Button
        size="sm"
        variant="ghost"
        disabled={!!wait}
        title={wait || undefined}
        onClick={() => void restoreSnapshot(envId, id, s)}
        className="opacity-0 transition-opacity duration-150 group-hover/snap:opacity-100 group-focus-within/snap:opacity-100 pointer-coarse:opacity-100 disabled:opacity-0"
      >
        Restore…
      </Button>
      <DropdownMenu entries={menu()} align="end" trigger={<IconButton label={`More for ${title || snapshotWhen(s)}`} icon={MoreHorizontal} size="icon-sm" />} />
    </div>
  );
}

/** Where the store's request to take a snapshot shows; the panel holds it, so it opens from every tab. */
export function SnapshotDialog({ envId, id }: { envId: string; id: string }) {
  const open = useSnapshotDialog(id);
  const { v, m } = useMachine(envId, id);
  const [name, setName] = useState("");
  const input = useRef<HTMLInputElement>(null);
  const close = () => askSnapshot(null);
  const take = () => {
    const n = name;
    setName("");
    close();
    void takeSnapshot(envId, id, n);
  };
  const clean = m.state === "off" || !!v?.agent;
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      size="sm"
      title="Take a snapshot"
      description="Keeps the disk as it is now, so you can go back to it. The machine runs on."
      initialFocus={input}
      footer={
        <>
          <Button onClick={close}>Cancel</Button>
          <Button variant="primary" icon={Camera} onClick={take}>
            Take snapshot
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          take();
        }}
      >
        <Field label="Name" hint="Optional. The date and time are added." htmlFor="vm-snapshot">
          <Input id="vm-snapshot" ref={input} value={name} maxLength={40} placeholder="before the upgrade" autoComplete="off" onChange={(e) => setName(e.target.value)} />
        </Field>
        <Quiet icon={clean ? Archive : PlugZap}>{clean ? "It will be clean: nothing writes to the disk in that moment." : `Its guest agent does not answer, so the disk will be ${CLEAN.no.label.toLowerCase()}. ${CLEAN.no.tip.split(". ")[1]}`}</Quiet>
      </form>
    </Dialog>
  );
}
