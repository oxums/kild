// Leftovers of deleted users (D311): git credentials and AI keys an admin
// kept when deleting someone (D309). Nothing can use them, so this section
// exists to delete them: one row per former user with counts, expandable to
// the records. Shown only when there are any; it springs open below the users
// list, so nothing above it moves.
import { ChevronRight, Copy, GitBranch, KeyRound, MoreHorizontal, PackageX, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { fullDate } from "@/tokens/logic";
import { useNow } from "@/tokens/parts";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Tip } from "@/ui/tooltip";
import type { LeftoverRecord, LeftoverUser } from "./api";
import { leftoverSummary, leftoverWho } from "./logic";
import { deleteLeftover, deleteLeftovers } from "./ops";
import { card, Person, Rows, Section } from "./parts";
import { useLeftovers } from "./queries";

export function Leftovers() {
  const q = useLeftovers();
  const list = q.data ?? [];
  const spring = useSpring("snappy");
  return (
    <AnimatePresence initial={false}>
      {list.length > 0 && (
        <motion.div key="leftovers" initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} transition={spring} className="overflow-hidden">
          <Section
            title="Left by deleted users"
            icon={PackageX}
            blurb="Git credentials and AI keys you kept when deleting someone. Their account is gone, so nothing can use them: delete them once you no longer need them for reference."
          >
            <div className={card}>
              <Rows items={list} keyOf={(o) => o.userId}>
                {(o) => <OwnerRow o={o} />}
              </Rows>
            </div>
          </Section>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function ownerMenu(o: LeftoverUser): MenuEntry[] {
  return [
    ...(o.email ? [{ kind: "item" as const, label: "Copy email", icon: Copy, onSelect: () => void copy(o.email!, "email") }] : []),
    { kind: "item", label: "Copy user id", icon: Copy, onSelect: () => void copy(o.userId, "user id") },
    { kind: "separator" },
    { kind: "item", label: "Delete all…", icon: Trash2, danger: true, onSelect: () => void deleteLeftovers(o) },
  ];
}

function OwnerRow({ o }: { o: LeftoverUser }) {
  const [open, setOpen] = useState(false);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const menu = useContextMenu(() => ownerMenu(o));
  const now = useNow();
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a control
    <div onContextMenu={menu}>
      <div className="group flex min-h-[52px] items-center gap-3 px-4 py-2">
        <button
          type="button"
          aria-expanded={open}
          aria-label={`${open ? "Hide" : "Show"} what ${leftoverWho(o)} left`}
          onClick={() => setOpen((v) => !v)}
          className="k-ring flex min-w-0 flex-1 cursor-pointer items-center gap-x-3 rounded-sm text-left max-[800px]:flex-wrap"
        >
          <motion.span animate={{ rotate: open ? 90 : 0 }} transition={spring} className="grid size-4 shrink-0 place-items-center text-fg-subtle">
            <ChevronRight size={14} />
          </motion.span>
          <span className="min-w-0 flex-1">
            <Person name={o.name || (o.email ? "" : "Deleted user")} email={o.email || o.userId} dim />
          </span>
          <span className="shrink-0 text-xs text-fg-muted tabular-nums max-[800px]:w-full max-[800px]:pl-[66px] max-[800px]:text-2xs">{leftoverSummary(o)}</span>
        </button>
        <Button size="sm" variant="ghost" icon={Trash2} className="text-danger" onClick={() => void deleteLeftovers(o)}>
          <span className="max-[800px]:sr-only">Delete all</span>
        </Button>
        <IconButton label="More" icon={MoreHorizontal} size="icon-sm" onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, ownerMenu(o))} />
      </div>
      <AnimatePresence initial={false}>
        {open && (
          <motion.ul
            key="records"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden border-t border-line/60 bg-surface-2/40"
          >
            <AnimatePresence initial={false}>
              {o.records.map((r) => (
                <motion.li
                  key={r.id}
                  initial={{ height: 0, opacity: 0 }}
                  animate={{ height: "auto", opacity: 1 }}
                  exit={{ height: 0, opacity: 0, x: reduce ? 0 : -8 }}
                  transition={spring}
                  className="overflow-hidden"
                >
                  <RecordRow o={o} r={r} now={now} />
                </motion.li>
              ))}
            </AnimatePresence>
          </motion.ul>
        )}
      </AnimatePresence>
    </div>
  );
}

function recordMenu(o: LeftoverUser, r: LeftoverRecord): MenuEntry[] {
  return [
    { kind: "item", label: r.kind === "git_credential" ? "Copy host" : "Copy provider", icon: Copy, onSelect: () => void copy(r.label, r.kind === "git_credential" ? "host" : "provider") },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void deleteLeftover(o, r) },
  ];
}

function RecordRow({ o, r, now }: { o: LeftoverUser; r: LeftoverRecord; now: number }) {
  const menu = useContextMenu(() => recordMenu(o, r));
  const Icon = r.kind === "git_credential" ? GitBranch : KeyRound;
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a control
    <div onContextMenu={menu} className="flex h-10 items-center gap-3 pr-4 pl-11 text-[13px]">
      <Icon size={13} className="shrink-0 text-fg-subtle" aria-hidden />
      <span className="min-w-0 truncate text-fg">{r.label}</span>
      <span className="shrink-0 text-2xs text-fg-subtle max-[800px]:sr-only">{r.kind === "git_credential" ? "git credential" : "AI key"}</span>
      {r.hint && <span className="shrink-0 font-mono text-2xs text-fg-muted max-[800px]:hidden">{r.hint}</span>}
      <span className="flex-1" />
      <Tip content={`Created ${fullDate(r.createdAt)}${r.lastUsedAt ? ` · last used ${fullDate(r.lastUsedAt)}` : ""}`}>
        <span className={cn("shrink-0 text-xs tabular-nums", r.lastUsedAt ? "text-fg-muted" : "text-fg-faint")}>{r.lastUsedAt ? `used ${ago(r.lastUsedAt, now)}` : `added ${ago(r.createdAt, now)}`}</span>
      </Tip>
      <IconButton label={`Delete the ${r.kind === "git_credential" ? "git credential" : "AI key"} for ${r.label}`} icon={Trash2} size="icon-sm" onClick={() => void deleteLeftover(o, r)} />
    </div>
  );
}
