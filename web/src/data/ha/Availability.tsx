// The Availability section of a Postgres database (D360): what a single one can
// become, or how its group is. It opens while the database is down, which is
// when it is needed most, and from any member.
//
// Rows keep their place: members stand by number, never by role, and what
// changes is a mark. The crown is one element that travels to the new primary
// (Heer & Robertson 2007: a change is seen better when it is animated), and
// a re-sorted list would be read again from the top. Everything above the notices has
// a fixed height, so a failover moves nothing under someone's pointer.
import { AlertTriangle, ArrowRightLeft, BadgeCheck, Check, CircleHelp, Crown, History, Info, MoreHorizontal, RotateCw, ShieldAlert, Undo2, X, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { runAction } from "@/actions/registry";
import type { Resource } from "@/api/types";
import { problemOf } from "@/backups/logic";
import { Stepper, useNow } from "@/backups/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { NodeTag, StateDot } from "@/nodes/parts";
import { CopyButton } from "@/panel/CopyButton";
import { SettingLink, settingNode } from "@/settings/SettingLink";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { Skeleton } from "@/ui/skeleton";
import { toneText } from "@/ui/status";
import { Tip, Truncated } from "@/ui/tooltip";
import { setHaUi, useHaUi } from "../store";
import { AddMachine, HaProblem, Levels, MemberName, TroubleLink } from "./bits";
import { cannotPromote, cannotRevert, detailOf, failoverText, healthTone, inOrder, lagText, memberTone, opText, primaryOf, retryOf, revertText, stateText, type HaMember, type HaOp, type HaState } from "./ha-logic";
import { goBackToSingle, startHa, useHa } from "./ha-ops";
import { groupMenu, memberMenu } from "./menus";
import { groupOf, isGroup } from "./parts";

const card = "rounded-md bg-surface shadow-[0_0_0_1px_var(--color-line)]";
// Heights the crown travels by.
const ADDRESS = 36;
const MEMBER = 52;
const GAP = 12;
const CROWN = 16;

export function Availability({ envId, resource: r }: { envId: string; resource: Resource }) {
  const t = { envId, id: groupOf(r) };
  const q = useHa(t);
  const { problem, dismissed } = useHaUi();
  const s = q.data;
  if (q.isError && !s)
    return (
      <HaProblem
        problem={problemOf(q.error)}
        actions={
          <Button size="sm" icon={RotateCw} onClick={() => q.refetch()}>
            Try again
          </Button>
        }
      />
    );
  if (!s) return isGroup(r) || r.ha ? <GroupSkeleton /> : <Skeleton className="h-[258px] w-full rounded-md" />;

  const failed = !s.op && s.last?.error && s.last.startedAt !== dismissed ? s.last : null;
  const retry = failed ? retryOf(failed) : null;
  const again = () => (retry === "revert" ? goBackToSingle(t) : retry && startHa(t, retry, s.members.find((m) => m.name === failed?.to)?.id));
  return (
    <div className="flex flex-col gap-3 pb-6">
      <output aria-atomic="true" className="sr-only">
        {s.op ? s.op.title : s.primary ? `${primaryOf(s)?.name} is the primary` : ""}
      </output>
      {s.group && !s.op && !s.primary && s.health === "down" && (
        <p role="alert" className="sr-only">
          No primary: writes fail
        </p>
      )}
      <AnimatePresence initial={false}>
        {problem?.id === t.id && (
          <Notice key="problem">
            <HaProblem
              problem={problemOf(problem.error)}
              actions={
                <Button size="xs" variant="ghost" onClick={() => setHaUi({ problem: null })}>
                  Dismiss
                </Button>
              }
            />
          </Notice>
        )}
      </AnimatePresence>
      {s.group ? <Group envId={envId} id={t.id} here={r.id} s={s} /> : <Offer s={s} onStart={() => startHa(t, "wizard")} />}
      <AnimatePresence initial={false}>
        {s.op && (
          <Notice key="op">
            <Steps op={s.op} />
          </Notice>
        )}
        {failed && (
          <Notice key="failed">
            <p className="mb-1.5 text-xs text-fg-muted">{failed.title}: this did not work.</p>
            <HaProblem
              problem={failed.error!}
              actions={
                <>
                  <Button size="xs" variant="ghost" onClick={() => setHaUi({ dismissed: failed.startedAt })}>
                    Dismiss
                  </Button>
                  {retry && (
                    <Button size="xs" onClick={() => again() as Promise<unknown>}>
                      Try again…
                    </Button>
                  )}
                </>
              }
            />
          </Notice>
        )}
      </AnimatePresence>
    </div>
  );
}

/** Comes and goes with its height, below what has to stay in place. */
function Notice({ children }: { children: ReactNode }) {
  const spring = useSpring("snappy");
  return (
    <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-m-px overflow-hidden">
      <div className="p-px">{children}</div>
    </motion.div>
  );
}

function GroupSkeleton() {
  return (
    <div className="flex flex-col gap-3" aria-busy aria-label="Asking the members">
      <Skeleton className="h-14 rounded-md" />
      <Skeleton className="h-[72px] rounded-md" />
      <Skeleton className="h-[156px] rounded-md" />
      <Skeleton className="h-5 w-56" />
      <Skeleton className="h-5 w-40" />
    </div>
  );
}

// ---------------------------------------------------------------- a single Postgres

function Offer({ s, onStart }: { s: HaState; onStart(): void }) {
  const o = s.offer;
  if (!s.enabled || !o)
    return (
      <div className={cn(card, "p-3")}>
        <h3 className="text-[13px] font-medium text-fg">High availability is turned off</h3>
        <p className="mt-0.5 text-xs text-pretty text-fg-muted">
          Turn on <SettingLink k="pgha.enabled" /> to keep copies of this database on other machines.
        </p>
      </div>
    );
  return (
    <div className={cn(card, "flex flex-col gap-3 p-3")}>
      <div>
        <h3 className="flex items-center gap-1.5 text-[13px] font-medium text-fg">
          <Crown size={14} aria-hidden className="text-accent" />
          Make highly available
        </h3>
        <p className="mt-1 min-h-8 text-xs text-pretty text-fg-muted">{settingNode(o.why)}</p>
      </div>
      <Levels level={o.level} />
      <div className="flex min-h-7 items-center justify-between gap-3">
        {o.machines < 3 ? <AddMachine /> : <span className="text-xs text-fg-subtle">You can go back later.</span>}
        <Button size="sm" variant="primary" onClick={onStart}>
          Make highly available…
        </Button>
      </div>
    </div>
  );
}

// ---------------------------------------------------------------- a group

function Group({ envId, id, here, s }: { envId: string; id: string; here: string; s: HaState }) {
  const t = { envId, id };
  const now = useNow();
  const members = inOrder(s.members);
  const row = members.findIndex((m) => m.id === s.primary);
  const promote = !cannotPromote(s);
  const [how, help] = detailOf(s);
  const onContextMenu = useContextMenu(() => groupMenu(envId, id, s));
  return (
    <>
      <div className={cn(card, "flex h-14 items-center gap-2.5 px-3")} onContextMenu={onContextMenu}>
        <StateDot tone={healthTone[s.health ?? ""]} />
        <div className="min-w-0 flex-1">
          <p className={cn("truncate text-[13px] leading-[18px] font-medium", s.health === "down" ? toneText.crashed : "text-fg")}>{s.headline}</p>
          <Truncated as="p" className="line-clamp-2 text-2xs leading-[15px] whitespace-normal text-fg-muted">
            {how}
          </Truncated>
        </div>
        {promote && (
          <Button size="sm" variant="danger" icon={Crown} onClick={() => startHa(t, "promote")}>
            Promote…
          </Button>
        )}
        {/* Nothing to arrange or copy before the group stands. store-read-ok: keyed on s, the state the entries depend on */}
        {members.length > 0 && <DropdownMenu align="end" entries={groupMenu(envId, id, s)} trigger={<IconButton label="More for this group" size="icon-sm" icon={MoreHorizontal} />} />}
      </div>

      <AnimatePresence initial={false}>
        {help && (
          <Notice key="help">
            <Warning icon={AlertTriangle}>
              {settingNode(help)} <TroubleLink />
            </Warning>
          </Notice>
        )}
      </AnimatePresence>

      {members.length > 0 && (
        <>
          <div className="relative flex flex-col" style={{ gap: GAP }}>
            <div className={card}>
              <Address label="Writes" address={s.writeAddress} what="the write address" tip="Always goes to the primary" />
              <Address label="Reads" address={s.readAddress} what="the read-only address" tip="Goes to the copies, or to the primary while there is none" />
            </div>
            <ul aria-label="Members" className={card}>
              {members.map((m) => (
                <Member key={m.id} envId={envId} dbId={id} m={m} s={s} primary={m.id === s.primary} here={m.id === here && here !== id} />
              ))}
            </ul>
            <CrownMark row={row} />
          </div>
          <Votes s={s} />
          <Line icon={History}>
            <Truncated>{s.failover ? failoverText(s.failover, now) : "It never had to fail over"}</Truncated>
            {s.failover && <Truncated className="text-fg-subtle">{`from ${s.failover.from}, ${new Date(s.failover.at).toLocaleString()}`}</Truncated>}
          </Line>
          <div className="flex h-9 items-center gap-2">
            <Undo2 size={13} aria-hidden className="shrink-0 text-fg-subtle" />
            <span className="min-w-0 flex-1 truncate text-xs text-fg-muted">{revertText(s, now)}</span>
            <WhyNot reason={cannotRevert(s)}>
              <Button size="xs" variant="ghost" disabled={!!cannotRevert(s)} onClick={() => runAction("data.ha_revert", { targets: [id], envId }) as Promise<unknown>}>
                Go back…
              </Button>
            </WhyNot>
          </div>
          <AnimatePresence initial={false}>
            {s.failsafe && !s.detail?.startsWith("No voter answers") && (
              <Notice key="failsafe">
                <Warning icon={ShieldAlert}>No voter answers. The primary goes on because it reaches every member, and stops taking writes when it loses one.</Warning>
              </Notice>
            )}
            {s.certificates?.warning && (
              <Notice key="certificates">
                <Warning icon={BadgeCheck}>
                  The certificates of this group end on {new Date(s.certificates.until).toLocaleDateString("en-GB", { day: "numeric", month: "long" })}. {s.certificates.warning}
                </Warning>
              </Notice>
            )}
            {s.improve && !s.op && (
              <Notice key="improve">
                <Warning
                  icon={Info}
                  quiet
                  action={
                    <Button size="xs" icon={ArrowRightLeft} onClick={() => startHa(t, "wizard")}>
                      Arrange again…
                    </Button>
                  }
                >
                  {settingNode(s.improve)}
                </Warning>
              </Notice>
            )}
          </AnimatePresence>
        </>
      )}
    </>
  );
}

/** A disabled button can't show a tooltip itself. */
const WhyNot = ({ reason, children }: { reason: string | false; children: ReactNode }) => (
  <Tip content={reason} disabled={!reason}>
    <span className="inline-flex">{children}</span>
  </Tip>
);

const Line = ({ icon: Icon, children }: { icon: LucideIcon; children: ReactNode }) => (
  <div className="flex h-5 items-center gap-2 text-xs text-fg-muted">
    <Icon size={13} aria-hidden className="shrink-0 text-fg-subtle" />
    <span className="flex min-w-0 gap-1.5">{children}</span>
  </div>
);

function Warning({ icon: Icon, quiet, action, children }: { icon: LucideIcon; quiet?: boolean; action?: ReactNode; children: ReactNode }) {
  return (
    <div className={cn("flex items-start gap-2 rounded-md p-2.5 text-xs", quiet ? "bg-surface-2" : "bg-warning/8 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]")}>
      <Icon size={14} aria-hidden className={cn("mt-0.5 shrink-0", quiet ? "text-fg-subtle" : "text-warning")} />
      <p className="min-w-0 flex-1 text-pretty text-fg-muted">{children}</p>
      {action}
    </div>
  );
}

function Address({ label, address, what, tip }: { label: string; address: string | undefined; what: string; tip: string }) {
  return (
    <div className="flex items-center gap-2 pr-1.5 pl-9 not-first:border-t not-first:border-line/60" style={{ height: ADDRESS }}>
      <span title={tip} className="w-12 shrink-0 text-xs text-fg-subtle">
        {label}
      </span>
      <Truncated className="min-w-0 flex-1 font-mono text-xs text-fg select-text">{address ?? ""}</Truncated>
      {address && <CopyButton text={address} what={what} />}
    </div>
  );
}

function Member({ envId, dbId, m, s, primary, here }: { envId: string; dbId: string; m: HaMember; s: HaState; primary: boolean; here: boolean }) {
  const entries = () => memberMenu(envId, dbId, m, s);
  const onContextMenu = useContextMenu(entries);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: the row has the same menu as a button
    <li aria-current={primary || undefined} onContextMenu={onContextMenu} className="flex items-center gap-2 pr-1.5 pl-9 transition-colors duration-150 not-first:border-t not-first:border-line/60 hover:bg-tint/[0.02]" style={{ height: MEMBER }}>
      <div className="min-w-0 flex-1">
        <div className="flex h-5 items-center gap-1.5">
          <span className="flex min-w-0 text-[13px] text-fg">
            <MemberName name={m.name} />
          </span>
          {primary && <span className="sr-only">, the primary</span>}
          <NodeTag name={m.nodeName} />
          {here && <span className="shrink-0 text-2xs text-fg-subtle">this one</span>}
          <span className="tabular ml-auto shrink-0 pl-1 text-2xs text-fg-muted">{lagText(m)}</span>
        </div>
        <div className="flex h-4 items-center gap-1.5">
          <StateDot tone={memberTone(m, s)} />
          <span className="truncate text-2xs text-fg-muted">{stateText(m, s)}</span>
          <span className="ml-auto flex shrink-0 gap-1">
            {m.waits && <Chip tip="It starts again with a change as soon as all the others are well.">restarts for a change soon</Chip>}
            {m.sync && <Chip tip="Every write waits for this one.">sync</Chip>}
          </span>
        </div>
      </div>
      {/* store-read-ok: keyed on m and s, the state the entries depend on */}
      <DropdownMenu align="end" entries={entries()} trigger={<IconButton label={`More for ${m.name}`} size="icon-sm" icon={MoreHorizontal} />} />
    </li>
  );
}

const Chip = ({ tip, children }: { tip: string; children: ReactNode }) => (
  <Tip content={tip}>
    <span className="k-rise inline-flex h-4 items-center rounded-full bg-tint/[0.07] px-1.5 text-[10px] leading-none font-medium text-fg-muted">{children}</span>
  </Tip>
);

/** Row -1: nobody is the primary, and the crown waits at the address the writes go to. */
function CrownMark({ row }: { row: number }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const y = row < 0 ? (ADDRESS - CROWN) / 2 : 2 * ADDRESS + GAP + row * MEMBER + (MEMBER - CROWN) / 2;
  const opacity = row < 0 ? 0.45 : 1;
  const mark = <Crown size={CROWN} fill="currentColor" fillOpacity={0.25} />;
  const at = "pointer-events-none absolute top-0 left-2.5 text-accent";
  // Without motion it fades out here and in there.
  if (reduce)
    return (
      <AnimatePresence initial={false}>
        <motion.span key={row} aria-hidden data-crown={row} className={at} style={{ y }} initial={{ opacity: 0 }} animate={{ opacity }} exit={{ opacity: 0 }} transition={spring}>
          {mark}
        </motion.span>
      </AnimatePresence>
    );
  return (
    <motion.span aria-hidden data-crown={row} className={at} initial={false} animate={{ y, opacity }} transition={spring}>
      {mark}
    </motion.span>
  );
}

const WATCHDOG = "A primary that freezes and wakes up again could take writes for a moment, before it sees that another one took over. A watchdog device would restart its machine first. Containers have none.";

/** Who decides, with a mark and a word for each: colour alone says nothing to many people. */
function Votes({ s }: { s: HaState }) {
  return (
    <div className="flex min-h-5 flex-wrap items-center gap-x-2.5 gap-y-1 text-xs text-fg-muted">
      <span title="A vote says who the primary is. More than half have to agree, so there are never two.">Votes:</span>
      <ul className="contents">
        {s.voters.map((v) => (
          <li key={v.id} className="inline-flex items-center gap-1" title={`${v.name} on ${v.nodeName || "this server"} ${v.ok ? "answers" : "does not answer"}`}>
            <span className="max-w-28 truncate text-fg">{v.nodeName || v.name}</span>
            {v.ok ? <Check size={12} strokeWidth={3} aria-hidden className="text-live" /> : <X size={12} strokeWidth={3} aria-hidden className="text-crashed" />}
            <span className="sr-only">{v.ok ? "answers" : "does not answer"}</span>
          </li>
        ))}
      </ul>
      <span className="tabular">{s.needed} needed</span>
      {!s.watchdog && (
        <Tip content={WATCHDOG}>
          <button type="button" aria-label="What a frozen primary can do" className="k-ring grid size-5 place-items-center rounded-full text-fg-subtle outline-none transition-colors duration-150 hover:text-fg">
            <CircleHelp size={13} aria-hidden />
          </button>
        </Tip>
      )}
    </div>
  );
}

// ---------------------------------------------------------------- what runs now

function Steps({ op }: { op: HaOp }) {
  return (
    <div className={cn(card, "flex flex-col gap-3 p-3")}>
      <div>
        <h3 className="text-[13px] font-medium text-fg">{op.undoing ? "Going back to what was" : op.title}</h3>
        <p className={cn("mt-0.5 flex gap-1.5 text-xs text-pretty", op.undoing ? "text-warning" : "text-fg-muted")}>
          {op.undoing && <AlertTriangle size={13} aria-hidden className="mt-px shrink-0" />}
          {op.undoing ? "A step did not work. Kild puts everything back as it was, by itself." : "You can close this, it goes on."}
        </p>
      </div>
      <Stepper steps={op.steps} labels={{ list: opText(op) || op.title, steps: Object.fromEntries(op.steps.map((x) => [x.name, x.title])) }} />
      {/* Reserved, so a step that is tried again moves nothing. */}
      <Truncated as="p" className="line-clamp-2 h-8 text-2xs leading-4 whitespace-normal text-fg-subtle">
        {op.trouble ? `Tried again: ${op.trouble}` : ""}
      </Truncated>
    </div>
  );
}
