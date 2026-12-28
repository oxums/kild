// The part of the Instances page about signing in (D388). One section for both
// sides of it: this instance signs people in on others, or people come in here
// through another one. The switch stays in its place in every state, asks
// nobody, and works while the main instance is silent.
//
// Research: Nielsen Norman Group, "Toggle Switch Guidelines" (it takes effect
// at once, without a Save); Apple's guidelines on toggles (in a list, the row
// says what its switch is for).
import { ArrowRight, Hourglass, KeyRound, LogIn, MoreHorizontal, ScrollText, ShieldOff, TriangleAlert, UserSearch } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { useNow } from "@/backups/parts";
import { Problem } from "@/data/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { StateDot } from "@/nodes/parts";
import { AutoHeight, Swap } from "@/screens/authorize-parts";
import { SettingText } from "@/settings/SettingLink";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { Tip, Truncated } from "@/ui/tooltip";
import type { PeerView } from "../api";
import type { IssuerClient, IssuerUntold, IssuerView, MainView } from "./api";
import { clientText, follows, mainText, untoldText } from "./logic";
import { clientMenu, issueMenu, mainMenu, type SignInActions } from "./menus";
import * as ops from "./ops";
import { useIssuer, useMain } from "./queries";

const NOTE = "One of your instances can sign people in on the others. Everybody keeps their password on each, for when it is down.";

export function SignInSection({ items, a }: { items: PeerView[]; a: SignInActions }) {
  const issuer = useIssuer(true);
  const main = useMain(true);
  const m = main.data;
  const v = issuer.data;
  const error = main.error ?? issuer.error;
  const used = !!m && m.state !== "none";
  return (
    <section className="mt-6" aria-label="One sign-in">
      <h2 className="text-[13px] font-medium text-fg">{v?.enabled ? "Sign-in for the others" : "One sign-in"}</h2>
      <p className="mt-0.5 mb-2 max-w-2xl text-2xs text-pretty text-fg-subtle">{NOTE}</p>
      {m && v ? (
        <ul className="overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
          {used && (!v.enabled || !!(m.sessions || m.made || m.accounts)) && <MainRow m={m} a={a} onPage={items.some((x) => x.peer.instanceId === m.instanceId)} />}
          {!follows(m) && <IssueRow v={v} a={a} />}
          {!used && !v.enabled && <UseRow a={a} />}
          <AnimatePresence initial={false}>
            {v.enabled && !v.clients.length && (
              <Grow key="none">
                <p className="px-4 py-3 text-xs text-pretty text-fg-subtle">{items.length ? "Nobody uses it yet. In the menu of a card, choose Let people sign in there." : "Add your other instances to this page first."}</p>
              </Grow>
            )}
            {v.enabled && v.clients.map((c) => <ClientRow key={c.peerId} c={c} v={items.find((x) => x.peer.id === c.peerId)} a={a} />)}
            {v.untold.map((u) => (
              <UntoldRow key={`${u.peerId}-${u.name}-${u.since}`} u={u} />
            ))}
          </AnimatePresence>
        </ul>
      ) : error ? (
        <Problem error={error} onRetry={() => Promise.all([main.refetch(), issuer.refetch()])} />
      ) : (
        <div className="flex h-[105px] flex-col justify-around rounded-lg bg-surface px-4 shadow-[0_0_0_1px_var(--color-line)]" aria-busy>
          <Skeleton className="h-8 w-72 max-w-full" />
          <Skeleton className="h-8 w-60 max-w-full" />
        </div>
      )}
    </section>
  );
}

/** A row that comes and goes with its height, so the ones below move with it and nothing jumps. */
function Grow({ children, onContextMenu }: { children: ReactNode; onContextMenu?: ReturnType<typeof useContextMenu> }) {
  const spring = useSpring("snappy");
  return (
    <motion.li initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} onContextMenu={onContextMenu} className="overflow-hidden not-first:border-t not-first:border-line">
      {children}
    </motion.li>
  );
}

const More = ({ name, entries }: { name: string; entries: MenuEntry[] }) => (
  <span className="-mr-1.5 shrink-0">
    <DropdownMenu align="end" entries={entries} trigger={<IconButton label={`More for ${name}`} size="icon-sm" icon={MoreHorizontal} />} />
  </span>
);

function Row({ icon, title, detail, children }: { icon: ReactNode; title: ReactNode; detail?: ReactNode; children?: ReactNode }) {
  return (
    <div className="flex min-h-13 items-center gap-2.5 px-4 py-2 text-xs">
      <span aria-hidden className="grid size-4 shrink-0 place-items-center text-fg-subtle">
        {icon}
      </span>
      <span className="flex min-w-0 flex-1 flex-col leading-4">
        <span className="text-pretty text-fg">{title}</span>
        {detail && <span className="text-2xs leading-4 text-pretty text-fg-subtle select-text">{detail}</span>}
      </span>
      {children}
    </div>
  );
}

function IssueRow({ v, a }: { v: IssuerView; a: SignInActions }) {
  const entries = issueMenu(a);
  const menu = useContextMenu(() => entries);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: every entry is also in "more"
    <li onContextMenu={menu} className="not-first:border-t not-first:border-line">
      <Row
        icon={v.title ? <TriangleAlert size={14} className="text-warning" /> : <LogIn size={14} />}
        title={<label htmlFor="k-signin-issue">Sign people in on my other instances</label>}
        detail={v.title ? <SettingText text={`${v.title}. ${v.detail ?? ""}`} /> : v.enabled ? undefined : "With the account they have here, on the ones you choose."}
      >
        <Switch id="k-signin-issue" checked={v.enabled} onCheckedChange={(on) => void ops.issue(on)} />
        <More name="Sign people in on my other instances" entries={entries} />
      </Row>
    </li>
  );
}

function UseRow({ a }: { a: SignInActions }) {
  return (
    <li className="border-t border-line">
      <Row icon={<KeyRound size={14} />} title="People sign in here with accounts of this instance" detail="Another one can sign them in too.">
        <Button size="sm" onClick={a.enterCode}>
          Use a main instance
        </Button>
      </Row>
    </li>
  );
}

function MainRow({ m, a, onPage }: { m: MainView; a: SignInActions; onPage: boolean }) {
  const now = useNow();
  const t = mainText(m, now);
  const on = follows(m);
  const entries = mainMenu(m, a, onPage);
  const menu = useContextMenu(() => entries);
  const toggle = (to: boolean) => (to ? (m.state === "off" ? void ops.switchOn(m) : a.enterCode()) : void ops.switchOff(m));
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: every entry is also in "more"
    <li onContextMenu={menu}>
      <div className="flex min-h-13 items-center gap-2.5 px-4 py-2 text-xs">
        <span className="grid size-4 shrink-0 place-items-center">
          <StateDot tone={t.tone} />
        </span>
        {/* The words change with the state. The switch does not move, and is not drawn anew. */}
        <div className="min-w-0 flex-1" aria-live="polite">
          <AutoHeight>
            <Swap k={m.state}>
              <p className="leading-4 text-pretty text-fg">{t.title}</p>
              <p className="text-2xs leading-4 text-pretty text-fg-subtle select-text">
                <SettingText text={t.detail} />
              </p>
            </Swap>
          </AutoHeight>
        </div>
        <Switch aria-label={`Sign people in here through ${m.name ?? "the main instance"}`} checked={on} onCheckedChange={toggle} />
        <More name={t.title} entries={entries} />
      </div>
      <div className="flex min-h-11 flex-wrap items-center justify-between gap-x-3 gap-y-1 border-t border-line px-4 py-1.5">
        <Button size="xs" variant="ghost" icon={ScrollText} className="-ml-2" onClick={() => ops.showDone(m)}>
          Audit log of these sessions
        </Button>
        <span className="ml-auto flex items-center gap-1.5">
          {!on && !!m.accounts && (
            <Button size="xs" variant="ghost" icon={UserSearch} title="People made them here when they came through it, and nobody checked their addresses" onClick={ops.showUnchecked}>
              {ops.toCheck(m.accounts)}
            </Button>
          )}
          {m.state !== "cut_off" && (
            <Button size="xs" variant="ghost" icon={ShieldOff} className="text-danger hover:not-disabled:bg-danger/10 hover:not-disabled:text-danger" onClick={() => ops.cutOff(m)}>
              Cut off…
            </Button>
          )}
          {(m.state === "cut_off" || m.state === "ended" || m.state === "problem") && (
            <Button size="xs" icon={KeyRound} onClick={a.enterCode}>
              {m.state === "problem" ? "New setup code" : "Use a main instance"}
            </Button>
          )}
        </span>
      </div>
    </li>
  );
}

/** Seconds count down only while a setup code waits. */
function ClientRow({ c, v, a }: { c: IssuerClient; v?: PeerView; a: SignInActions }) {
  const now = useNow(c.offerUntil ? 1000 : undefined);
  const t = clientText(c, now);
  const entries = v ? clientMenu(v, a) : [];
  const menu = useContextMenu(() => entries);
  const name = v?.peer.name ?? "An instance that is not on this page any more";
  return (
    <Grow onContextMenu={menu}>
      <Row icon={t.tone === "queued" ? <Hourglass size={13} /> : <StateDot tone={t.tone} />} title={<Truncated>{name}</Truncated>} detail={<span className="tabular">{t.text}</span>}>
        {v && c.state === "on" && (
          <Button size="xs" variant="ghost" iconRight={ArrowRight} className="hidden sm:inline-flex" onClick={() => a.people(v)}>
            Who may sign in
          </Button>
        )}
        {v && <More name={name} entries={entries} />}
      </Row>
    </Grow>
  );
}

function UntoldRow({ u }: { u: IssuerUntold }) {
  const now = useNow();
  return (
    <Grow>
      <Tip content={u.error}>
        <div>
          <Row icon={<TriangleAlert size={14} className="text-warning" />} title={untoldText(u, now)} />
        </div>
      </Tip>
    </Grow>
  );
}

/** A small word on a card, that springs on when it comes. */
export function Mark({ on, tone, children }: { on: boolean; tone?: "accent"; children: ReactNode }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <AnimatePresence initial={false}>
      {on && (
        <motion.span
          initial={{ opacity: 0, scale: reduce ? 1 : 0.4 }}
          animate={{ opacity: 1, scale: 1 }}
          exit={{ opacity: 0, scale: reduce ? 1 : 0.6 }}
          transition={spring}
          className={cn("shrink-0 rounded-full px-1.5 text-[10px] leading-4 font-medium whitespace-nowrap", tone === "accent" ? "bg-accent/14 text-accent" : "bg-tint/[0.07] text-fg-muted")}
        >
          {children}
        </motion.span>
      )}
    </AnimatePresence>
  );
}
