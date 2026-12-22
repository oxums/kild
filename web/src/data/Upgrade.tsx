// The guided upgrade where a database's image is chosen (D364): the card on
// top of the Image section, which follows the upgrade from "a newer version is
// out" to "go back", and the offer in front of the empty volume (D113). The
// card stays for as long as there is a way back, like Vercel's "Instant
// Rollback" and Railway's revert.
import { AlertTriangle, ArrowUpCircle, CircleCheck, MoreHorizontal, PlayCircle, ScrollText, Trash2, Undo2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useNow } from "@/backups/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerClassic } from "@/ui/spinners";
import { Tip, Truncated } from "@/ui/tooltip";
import { canGoBack, cardOf, fromName, imageAt, isBusy, keeperOf, leftWords, newerMajors, pgMajor, type UpgradeCardView, type UpgradeState } from "./upgrade-logic";
import { goBack, keepLabel, keepVersion, showUpgrade, type Target } from "./upgrade-ops";

const tones: Record<UpgradeCardView["tone"], string> = { idle: "text-accent", busy: "text-building", ready: "text-accent", done: "text-live", bad: "text-crashed" };
const icons = { idle: ArrowUpCircle, ready: PlayCircle, done: CircleCheck, bad: AlertTriangle };

function cardMenu(t: Target, s: UpgradeState, newer: number[]): MenuEntry[] {
  const busy: string | false = isBusy(s) ? "Something runs already: wait for it, or stop it" : false;
  const keeper = keeperOf(s);
  const top = newer.at(-1);
  const giveUp: MenuEntry[] = keeper ? [{ kind: "separator" }, { kind: "item", label: keepLabel(keeper), icon: Trash2, danger: true, onSelect: () => void keepVersion(t) }] : [];
  return [
    { kind: "item", label: s.rehearsal || s.run ? "Show details" : "Upgrade Postgres…", icon: ScrollText, onSelect: () => showUpgrade(t) },
    ...(top && (s.rehearsal || s.run) ? [{ kind: "item" as const, label: `Upgrade to ${top}…`, icon: ArrowUpCircle, disabled: busy, onSelect: () => showUpgrade(t, imageAt(s.image, top)) }] : []),
    ...(s.run?.canRevert ? [{ kind: "item" as const, label: `Go back to ${fromName(s.run)}…`, icon: Undo2, disabled: canGoBack(s) ? false : busy, onSelect: () => void goBack(t) }] : []),
    ...giveUp,
  ];
}

export function UpgradeCard({ target: t, s, on }: { target: Target; s: UpgradeState; on: boolean }) {
  const listed = useSetting("ui.add.versions.postgres");
  const now = useNow();
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  const newer = newerMajors(pgMajor(s.image) || s.major, listed);
  const menu = useContextMenu(() => cardMenu(t, s, newer));
  const c = cardOf(s, newer, now, on);
  if (!c) return null;
  const until = keeperOf(s)?.keptUntil;
  const Icon = c.tone === "busy" ? null : icons[c.tone];
  const hide = { opacity: 0, scale: reduce ? 1 : 0.5 };
  return (
    <div onContextMenu={menu} className="flex h-14 items-center gap-2.5 rounded-md bg-surface px-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <span className={cn("grid size-7 shrink-0 place-items-center", tones[c.tone])}>
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span key={c.tone} initial={hide} animate={{ opacity: 1, scale: 1 }} exit={hide} transition={bouncy} className="grid place-items-center">
            {Icon ? <Icon size={18} strokeWidth={1.8} aria-hidden /> : <SpinnerClassic size={16} />}
          </motion.span>
        </AnimatePresence>
      </span>
      <div className="min-w-0 flex-1">
        <Truncated as="p" className="text-xs font-medium text-fg">
          {c.title}
        </Truncated>
        <Tip content={until ? `Until ${new Date(until).toLocaleString()}` : null} disabled={!until}>
          <p className="h-4 truncate text-2xs text-fg-subtle" title={until ? undefined : c.sub}>
            {c.sub}
          </p>
        </Tip>
      </div>
      <Button size="sm" variant={c.tone === "idle" || c.tone === "ready" ? "primary" : "secondary"} onClick={() => (c.goBack ? goBack(t) : showUpgrade(t))}>
        {c.action}
      </Button>
      {c.tone !== "idle" && <DropdownMenu align="end" trigger={<IconButton label="More" icon={MoreHorizontal} size="icon-sm" />} entries={cardMenu(t, s, newer)} />}
    </div>
  );
}

/** In front of the empty volume, once a newer version is picked. */
export function UpgradeOffer({ s, to, onStart }: { s: UpgradeState | undefined; to: number; onStart(): void }) {
  return (
    <div className="flex items-start gap-3 rounded-md bg-accent/[0.07] p-2.5 shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_35%,transparent)]">
      <ArrowUpCircle size={16} aria-hidden className="mt-0.5 shrink-0 text-accent" />
      <span className="min-w-0 flex-1">
        <span className="block text-xs font-medium text-fg">Upgrade the data to {to}</span>
        <span className="block text-2xs text-pretty text-fg-muted">
          {!s || s.supported
            ? `Everything comes along. Kild rehearses it on a copy, compares every table, and only then stops writes for a moment.${s ? ` You can go back for ${leftWords(new Date(s.revertWindowMs).toISOString(), 0)}.` : ""}`
            : s.reason}
        </span>
      </span>
      <Button size="sm" variant="primary" onClick={onStart}>
        Upgrade…
      </Button>
    </div>
  );
}
