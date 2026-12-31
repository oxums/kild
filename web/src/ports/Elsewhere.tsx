// The two buttons for a public port that nobody gets to where it opens: Proxy
// through another server, or Switch the service to it. While Kild tries the
// servers from outside the buttons stand there at full size, so the answer
// moves nothing. A server that cannot take it is in the menu with the reason,
// because "why is it not there" is the next question.
//
// References: NN/g "Split Buttons" and Vonage Vivid's guidelines (the best
// choice on the button, the others one click away, the chevron a target of its
// own), Web Performance Calendar on skeletons (the size of what arrives).
import { ChevronDown, MoveRight, Plus, RotateCw, Server, Waypoints, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { router } from "@/app/router";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useIsAdmin } from "@/nodes/queries";
import { CopyButton } from "@/panel/CopyButton";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { Disclosure } from "@/ui/disclosure";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import type { PortServers, Proto } from "./api";
import { choicesOf, proxyNote, serverLabel, usable, type Choice } from "./logic";
import type { To } from "./ops";

/** So many reasons are read at a glance; the others are behind "more". */
const REASONS = 2;

export function Elsewhere({ kind, answer, error, trying, stuck, data, blocked, runBlocked, onAgain, onProxy, onRun }: {
  kind: Proto;
  answer?: PortServers;
  error?: unknown;
  trying: boolean;
  /** Nobody gets to the port where it opens now. */
  stuck: boolean;
  /** The service has volumes, which go along with it. */
  data: boolean;
  /** Why nothing here can be pressed. */
  blocked?: string | false;
  /** Why the service cannot go along, wherever to. */
  runBlocked?: string;
  onAgain(): void;
  onProxy(to: To): Promise<unknown>;
  onRun(to: To): Promise<unknown>;
}) {
  const spring = useSpring("snappy");
  const c = answer && choicesOf(answer, kind, stuck);
  const run = c?.run.map((x) => (runBlocked ? { ...x, why: runBlocked } : x));
  const view = !c ? (error && !trying ? "error" : "ways") : usable(c.proxy) || (run && usable(run)) ? "ways" : "none";
  const again: MenuEntry[] = [{ kind: "separator" }, { kind: "item", label: "Try them again", icon: RotateCw, onSelect: onAgain }];
  const entries = (title: string, list: Choice[], pick: (to: To) => Promise<unknown>): MenuEntry[] => [
    { kind: "label", label: title },
    ...list.map(({ s, why }): MenuEntry => ({ kind: "item", label: serverLabel(s), icon: Server, disabled: why ?? (blocked || false), onSelect: () => void pick(s) })),
    ...again,
  ];
  const proxy = (
    <Way
      key="proxy"
      icon={Waypoints}
      verb="Proxy through"
      main={!c?.runFirst}
      best={c && c.proxy[0]}
      note={(s) => proxyNote(s, kind)}
      wait="Trying your servers from outside"
      blocked={blocked}
      entries={c && c.proxy.length > 1 ? entries("Open the port on", c.proxy, onProxy) : undefined}
      onPick={onProxy}
    />
  );
  const second = (
    <AnimatePresence key="run" initial={false}>
      {run?.length !== 0 && ( // it runs on the only other server already
        <motion.div exit={{ height: 0, opacity: 0, marginTop: -6, overflow: "hidden" }} transition={spring}>
          <Way
            icon={MoveRight}
            verb="Switch to"
            main={!!c?.runFirst}
            best={run && run[0]}
            note={() => (data ? "It moves there, with its data" : "It moves there")}
            blocked={blocked}
            entries={run && run.length > 1 ? entries("Run it on", run, onRun) : undefined}
            onPick={onRun}
          />
        </motion.div>
      )}
    </AnimatePresence>
  );
  return (
    <AnimatePresence initial={false} mode="popLayout">
      <motion.div key={view} initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={spring} aria-busy={trying || undefined} className="shrink-0">
        {view === "ways" ? (
          <div className="flex flex-col gap-1.5">
            {c?.runFirst ? [second, proxy] : [proxy, second]}
            <output className="sr-only">{trying ? "Trying your servers from outside" : ""}</output>
          </div>
        ) : view === "error" ? (
          <Line text={`Could not try your servers. ${errText(error)}`} action={<Again onClick={onAgain} />} />
        ) : (
          <None list={c!.proxy} onAgain={onAgain} trying={trying} />
        )}
      </motion.div>
    </AnimatePresence>
  );
}

/** A split button of two lines: what it does and to which server, and what that costs. */
function Way({ icon, verb, main, best, note, wait, blocked, entries, onPick }: {
  icon: LucideIcon;
  verb: string;
  main: boolean;
  /** undefined: not known yet. */
  best?: Choice;
  note(s: Choice["s"]): string;
  /** What the first button says while the servers are tried. */
  wait?: string;
  blocked?: string | false;
  entries?: MenuEntry[];
  onPick(to: To): Promise<unknown>;
}) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const why = best && (best.why ?? (blocked || undefined));
  const variant = main && best && !why ? "primary" : "secondary";
  const more = !!entries;
  const rise = { initial: { opacity: 0, y: reduce ? 0 : 4 }, animate: { opacity: 1, y: 0 }, exit: { opacity: 0, transition: { duration: 0.08 } }, transition: spring };
  return (
    <fieldset className="flex" aria-label={best ? `${verb} ${best.s.name}` : verb}>
      <Button
        variant={variant}
        icon={icon}
        disabled={!best || !!why}
        aria-label={best && `${verb} ${best.s.name}. ${why ?? note(best.s)}`}
        onClick={() => best && onPick(best.s)}
        className={cn("h-11 min-w-0 flex-1 justify-start gap-2.5 px-3 text-left text-[13px] [&>span]:min-w-0", more && "rounded-r-none", !best && "disabled:opacity-100")}
      >
        <span className="flex min-w-0 flex-col items-start">
          <span className="flex max-w-full items-center gap-1 leading-[18px]">
            {verb}
            <AnimatePresence initial={false} mode="popLayout">
              {best ? (
                <motion.span key={best.s.name} {...rise} className="truncate font-semibold">
                  {best.s.name}
                </motion.span>
              ) : (
                <motion.span key="…" exit={rise.exit} className="k-skeleton h-3 w-20 rounded-xs bg-tint/[0.06]" />
              )}
            </AnimatePresence>
          </span>
          <span className="flex h-4 max-w-full items-center text-2xs font-normal opacity-70">
            {best ? (
              <motion.span key="note" initial={rise.initial} animate={rise.animate} transition={spring} className="truncate">
                {why ?? note(best.s)}
              </motion.span>
            ) : (
              (wait ?? <span className="k-skeleton h-2 w-28 rounded-xs bg-tint/[0.06]" />)
            )}
          </span>
        </span>
      </Button>
      {entries && (
        <DropdownMenu
          align="end"
          entries={entries}
          trigger={
            <Button
              variant={variant}
              icon={ChevronDown}
              aria-label={`${verb} another server`}
              className={cn("h-11 w-9 rounded-l-none px-0", variant === "primary" ? "ml-px" : "shadow-[0_1px_0_#ffffff0d_inset,0_0_0_1px_var(--color-line),-1px_0_0_0_var(--color-line)]")}
            />
          }
        />
      )}
    </fieldset>
  );
}

const Again = ({ onClick, pending }: { onClick(): void; pending?: boolean }) => (
  <Button size="xs" variant="ghost" icon={RotateCw} pending={pending} onClick={onClick}>
    Try again
  </Button>
);

/** No server can take it: which there are, why not, and the command that changes it. */
function None({ list, trying, onAgain }: { list: readonly Choice[]; trying: boolean; onAgain(): void }) {
  const rest = list.length - REASONS;
  return (
    <section className="flex flex-col gap-2">
      <div className="flex min-h-6 items-center gap-2">
        <h4 className="min-w-0 flex-1 font-medium text-fg">No other server can take it</h4>
        <Again onClick={onAgain} pending={trying} />
      </div>
      <ul className="flex flex-col gap-2">
        {list.slice(0, REASONS).map((x) => (
          <Reason key={x.s.id} {...x} />
        ))}
      </ul>
      {rest > 0 && (
        <Disclosure label={`${rest} more`}>
          <ul className="flex flex-col gap-2">
            {list.slice(REASONS).map((x) => (
              <Reason key={x.s.id} {...x} />
            ))}
          </ul>
        </Disclosure>
      )}
    </section>
  );
}

function Reason({ s, why }: Choice) {
  const admin = useIsAdmin();
  return (
    <li className="flex flex-col gap-1">
      <span className="leading-[18px] text-pretty text-fg-muted">
        {admin && s.id !== "server" ? (
          <button type="button" onClick={() => void router.navigate({ to: "/settings/nodes", search: { node: s.id } })} className="rounded-xs font-medium text-fg underline decoration-line-strong underline-offset-2 k-ring">
            {s.name}
          </button>
        ) : (
          <b className="font-medium text-fg">{s.name}</b>
        )}
        {": "}
        {s.reason ? [s.reason, s.fix].filter(Boolean).join(". ") : why}
      </span>
      {s.command && <Command text={s.command} on={s.on} />}
    </li>
  );
}

/** A command to copy, and where to run it. */
export function Command({ text, on }: { text: string; on?: string }) {
  return (
    <span className="flex items-center gap-1 rounded-xs bg-bg/60 pr-0.5 pl-2">
      <code className="min-w-0 flex-1 truncate font-mono text-2xs text-fg select-all" title={text}>
        {text}
      </code>
      {on && <span className="shrink-0 text-2xs text-fg-subtle">on {on}</span>}
      <CopyButton text={text} what="command" className="size-6" />
    </span>
  );
}

function Line({ text, action }: { text: ReactNode; action?: ReactNode }) {
  return (
    <div className="flex min-h-6 items-center gap-2">
      <span className="min-w-0 flex-1 text-pretty text-fg-muted">{text}</span>
      {action}
    </div>
  );
}

/** With one machine: what a second one would do here. */
export function SecondServer() {
  const admin = useIsAdmin();
  return (
    <Line
      text="A second server with an open port can take this over."
      action={
        admin && (
          <Button size="xs" icon={Plus} onClick={() => void router.navigate({ to: "/settings/nodes", search: { add: true } })}>
            Add a server
          </Button>
        )
      }
    />
  );
}
