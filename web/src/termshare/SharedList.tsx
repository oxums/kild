// What is shared of a service right now: guests in a terminal, then links that
// wait. Live over the one socket (terminal_share.updated). Digits sit in fixed
// tabular columns and a countdown that reaches zero takes its row out, so only
// rows that really come and go move. Each row's actions are buttons and also
// its context menu.
import { useQueryClient, type UseQueryResult } from "@tanstack/react-query";
import { Ban, Copy, Globe, MonitorUp, Power, RotateCcw, SquareTerminal, Terminal, TriangleAlert, UsersRound } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import { useDurationSetting } from "@/access/api";
import { countdown, durationWords } from "@/access/logic";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { claimGuest, copyAgain, copyBlocked, endGuest, revokeShare } from "./actions";
import type { TerminalGuestView, TerminalShareList, TerminalShareView } from "./api";
import { audienceWord, blockedWhy, clientOf, guestState, sessionsOf } from "./logic";
import { linkFor } from "./store";

/** The current time, ticking once a second while mounted. */
export function useNow(ms = 1000) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), ms);
    return () => clearInterval(t);
  }, [ms]);
  return now;
}

export function SharedList({ resourceId, q }: { resourceId: string; q: UseQueryResult<TerminalShareList> }) {
  const now = useNow();
  const soon = useDurationSetting("terminal.share.warn_before", 300) * 1000;
  // The server says when a guest's session is over; nobody says it of a link whose time runs out.
  const guests = (q.data?.sessions ?? []).filter((g) => g.resourceId === resourceId && !g.endedAt);
  const links = (q.data?.shares ?? []).filter((s) => s.resourceId === resourceId && s.state === "pending" && Date.parse(s.expiresAt) > now);
  const all = q.data?.sessions ?? [];

  return (
    <section aria-label="Shared now" className="-mx-5 border-t border-line px-5 pt-3">
      {q.isError ? (
        <div role="alert" className="flex items-start gap-3 rounded-lg bg-danger/10 px-3 py-2.5 text-danger">
          <TriangleAlert size={15} className="mt-0.5 shrink-0" aria-hidden />
          <p className="min-w-0 flex-1 text-pretty">{errText(q.error)}</p>
          <Button size="sm" icon={RotateCcw} onClick={() => q.refetch()}>
            Try again
          </Button>
        </div>
      ) : !q.data ? (
        <div className="flex flex-col gap-2" aria-busy>
          <Skeleton className="h-4 w-28" />
          <Skeleton className="h-12 w-full rounded-lg" />
        </div>
      ) : (
        <div className="flex flex-col gap-3">
          <AnimatePresence initial={false} mode="popLayout">
            {guests.length > 0 && (
              <Group key="guests" title="In a terminal now" n={guests.length}>
                {guests.map((g) => (
                  <Row key={g.id}>
                    <GuestRow g={g} now={now} soon={soon} />
                  </Row>
                ))}
              </Group>
            )}
            {links.length > 0 && (
              <Group key="links" title="Links waiting to be opened" n={links.length}>
                {links.map((s) => (
                  <Row key={s.id}>
                    <LinkRow s={s} now={now} soon={soon} running={sessionsOf(s.id, all).length} />
                  </Row>
                ))}
              </Group>
            )}
            {!guests.length && !links.length && (
              <motion.p key="empty" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} className="flex h-12 items-center gap-2.5 text-xs text-fg-subtle">
                <Terminal size={15} aria-hidden />
                Nothing is shared here yet. Links and guests show up here, live.
              </motion.p>
            )}
          </AnimatePresence>
        </div>
      )}
    </section>
  );
}

function Group({ title, n, children }: { title: string; n: number; children: ReactNode }) {
  const spring = useSpring("snappy");
  return (
    <motion.div layout="position" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={spring}>
      <h3 className="mb-1 flex items-center gap-1.5 text-xs text-fg-muted">
        {title}
        <span className="rounded-full bg-tint/[0.07] px-1.5 text-2xs leading-4 tabular-nums text-fg-subtle">{n}</span>
      </h3>
      <ul className="-mx-2">
        <AnimatePresence initial={false}>{children}</AnimatePresence>
      </ul>
    </motion.div>
  );
}

function Row({ children }: { children: ReactNode }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <motion.li initial={{ height: 0, opacity: 0, scale: reduce ? 1 : 0.96 }} animate={{ height: "auto", opacity: 1, scale: 1 }} exit={{ height: 0, opacity: 0, scale: reduce ? 1 : 0.97 }} transition={spring} className="overflow-hidden">
      {children}
    </motion.li>
  );
}

const rowClass = "group/row flex min-h-12 items-center gap-2.5 rounded-md px-2 py-1.5 transition-colors duration-150 hover:bg-tint/[0.035]";

// Names, labels and addresses are other people's and can be long: they wrap, nothing is cut off.
const title = "text-[13px] leading-5 [overflow-wrap:anywhere] text-fg";
const sub = "text-2xs [overflow-wrap:anywhere] text-fg-subtle";

function Left({ until, now, soon }: { until: string; now: number; soon: number }) {
  const left = Date.parse(until) - now;
  return (
    <Tip content={`Until ${new Date(until).toLocaleString()}`}>
      <span className={cn("w-[8ch] shrink-0 text-right max-sm:hidden font-mono text-xs tabular-nums transition-colors", left < soon ? "text-warning" : "text-fg-muted")}>{countdown(left)}</span>
    </Tip>
  );
}

/** On a phone the time left opens the second line instead, which gives the words the column. */
function LeftInline({ until, now, soon }: { until: string; now: number; soon: number }) {
  const left = Date.parse(until) - now;
  return <span className={cn("mr-1.5 font-mono tabular-nums sm:hidden", left < soon ? "text-warning" : "text-fg-muted")}>{countdown(left)}</span>;
}

const DOT = { live: "bg-live", away: "bg-restarting", idle: "bg-old" } as const;

/** A dot that breathes while somebody is typing in there. */
export function LiveDot({ tone, className }: { tone: keyof typeof DOT; className?: string }) {
  return (
    <span className={cn("relative grid size-2 shrink-0 place-items-center", className)} aria-hidden>
      {tone === "live" && <span className="absolute inset-0 animate-ping rounded-full bg-live/60 [animation-duration:2.4s] motion-reduce:hidden" />}
      <span className={cn("relative size-2 rounded-full transition-colors duration-300", DOT[tone])} />
    </span>
  );
}

function GuestRow({ g, now, soon }: { g: TerminalGuestView; now: number; soon: number }) {
  const qc = useQueryClient();
  const st = guestState(g);
  const claim = () => claimGuest(qc, g);
  const end = () => endGuest(qc, g);
  const menu: MenuEntry[] = [
    { kind: "item", label: "Claim…", icon: MonitorUp, onSelect: () => void claim() },
    { kind: "item", label: "End session…", icon: Power, danger: true, onSelect: () => void end() },
  ];
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the context menu repeats the row's buttons
    <div className={rowClass} onContextMenu={(e) => openContextMenu(e, menu)}>
      <Tip content={st.word}>
        <span className="grid size-5 shrink-0 place-items-center">
          <LiveDot tone={st.tone} />
        </span>
      </Tip>
      <div className="min-w-0 flex-1">
        <p className={title}>
          {g.name}
          {g.label && <span className="text-fg-subtle"> {g.label}</span>}
        </p>
        <p className={sub}>
          <LeftInline until={g.endsAt} now={now} soon={soon} />
          {[st.word, clientOf(g), g.address].join(", ")}
        </p>
      </div>
      <Left until={g.endsAt} now={now} soon={soon} />
      <Button size="sm" onClick={claim} title="Take this terminal over in a new tab">
        Claim
      </Button>
      <IconButton size="icon-sm" label="End session" icon={Power} onClick={end} className="hover:not-disabled:text-danger" />
    </div>
  );
}

function LinkRow({ s, now, soon, running }: { s: TerminalShareView; now: number; soon: number; running: number }) {
  const qc = useQueryClient();
  const link = linkFor(s.id);
  const revoke = () => revokeShare(qc, s, running);
  const Icon = s.audience === "everyone" ? Globe : UsersRound;
  const menu: MenuEntry[] = [
    { kind: "item", label: "Copy link", icon: Copy, disabled: copyBlocked(s), onSelect: () => void copyAgain(s) },
    { kind: "item", label: "Copy kild command", icon: SquareTerminal, disabled: copyBlocked(s), onSelect: () => void copyAgain(s, true) },
    { kind: "item", label: "Revoke…", icon: Ban, danger: true, onSelect: () => void revoke() },
  ];
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the context menu repeats the row's buttons
    <div className={rowClass} onContextMenu={(e) => openContextMenu(e, menu)}>
      <Tip content={audienceWord(s.audience)}>
        <span className="grid size-5 shrink-0 place-items-center text-fg-subtle">
          <Icon size={15} strokeWidth={1.8} aria-label={audienceWord(s.audience)} />
        </span>
      </Tip>
      <div className="min-w-0 flex-1">
        <p className={title}>{s.label || audienceWord(s.audience)}</p>
        <p className={sub}>
          <LeftInline until={s.expiresAt} now={now} soon={soon} />
          {s.uses} of {s.maxUses} used, {durationWords(s.sessionSeconds)} each, by {s.createdByName}
        </p>
      </div>
      {s.blocked && (
        <Tip content={blockedWhy(s.blocked)}>
          <TriangleAlert size={14} className="shrink-0 text-warning" aria-label={blockedWhy(s.blocked)} />
        </Tip>
      )}
      <Left until={s.expiresAt} now={now} soon={soon} />
      {link ? (
        <CopyButton text={link} what="the link" className="h-7 w-7" />
      ) : (
        <Tip content={copyBlocked(s) || undefined}>
          <span className="grid size-7 shrink-0 cursor-help place-items-center text-fg-subtle opacity-35">
            <Copy size={13} aria-hidden />
          </span>
        </Tip>
      )}
      <IconButton size="icon-sm" label="Revoke link" icon={Ban} onClick={revoke} className="hover:not-disabled:text-danger" />
    </div>
  );
}
