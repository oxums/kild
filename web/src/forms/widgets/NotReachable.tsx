// "Not reachable" on a public port's row, and the popup a click opens: where
// the connection stops, and each way to fix it with its button. The row itself
// says the two words only.
//
// With more than one server the first way is another server (D438): Proxy
// through it, or Switch the service to it. The picture then gains that server,
// and the broken line closes. The popup stays, because the new address is what
// people came for.
//
// References: NN/g's error message guidelines and Google's "Format error
// messages to enhance readability" (say the cause, then concrete steps; short
// first, the long part one click away), Cloudflare's own error pages (you,
// Cloudflare, the host in one line, and which of them fails).
import { Popover } from "@base-ui/react/popover";
import { useNavigate } from "@tanstack/react-router";
import { Activity, BrickWall, Cable, ChevronRight, CircleCheck, Clock3, Cloud, Server, ServerOff, Signpost, TriangleAlert, Undo2, Users, X, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import type { RoutePort } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { usePlacementOn } from "@/nodes/placement-queries";
import { CopyButton } from "@/panel/CopyButton";
import { portServersQuery, usePortServers, type PortSwitch } from "@/ports/api";
import { Command, Elsewhere, SecondServer } from "@/ports/Elsewhere";
import { choicesOf, SERVER, usable } from "@/ports/logic";
import { askProxy, asking, proxyThrough, showSwitch, switchTo, type PortRef, type To } from "@/ports/ops";
import { popupClass } from "@/tcphttp/TcpAddresses";
import { plural } from "@/tcphttp/logic";
import { Button } from "@/ui/button";
import { SpinnerFill } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { useQueryClient } from "@tanstack/react-query";
import { DocsLink } from "./common";
import { RowState, type RowTone } from "./DomainMeta";

/** The app's own state, which the name's problem would hide. */
const APP: Record<NonNullable<RoutePort["appState"]>, [LucideIcon, string, string]> = {
  listening: [CircleCheck, "text-live", "The port itself is open"],
  starting: [Clock3, "text-warning", "The app is still starting"],
  refusing: [TriangleAlert, "text-warning", "The app does not answer either"],
};

/** Whether nobody can connect to a port, whatever the app does. */
export const unreached = (port: RoutePort | undefined): port is RoutePort => port?.state === "proxied" || port?.state === "unreachable";

export function NotReachable({ at, name, port, via = SERVER, word, tone, open, onOpenChange, addresses, onTest, of, service, data, moving, staged, blocked, onVia, className }: {
  /** host:port, as people type it. */
  at: string;
  name: string;
  port: RoutePort;
  /** The server it opens on by the newest settings. */
  via?: string;
  /** The row's own word: it changes while this is open. */
  word: string;
  tone: RowTone;
  open: boolean;
  onOpenChange(open: boolean): void;
  /** TCP: its HTTP addresses. */
  addresses?: { made: number; blocked: string | false; open(): void };
  onTest?: () => void;
  /** Undefined: the service is not saved yet. */
  of?: PortRef;
  service: string;
  /** The service has volumes. */
  data?: boolean;
  /** The service is on its way to another server for this port. */
  moving?: PortSwitch;
  /** The server was picked, and waits with other changes. */
  staged?: boolean;
  /** Why nothing can be changed here. */
  blocked?: string | false;
  /** The port was opened on another server; for the form around this. */
  onVia?(to: string): void;
  className?: string;
}) {
  const navigate = useNavigate();
  // Fixed while it is closed: the row says so, and it must not open again by itself the next time.
  useEffect(() => () => onOpenChange(false), []); // eslint-disable-line react-hooks/exhaustive-deps
  const go = (f: () => void) => () => {
    onOpenChange(false);
    f();
  };
  const inMenu = (t: EventTarget | null | undefined) => t instanceof Element && !!t.closest("[data-k-menu]");
  // At the whole row, so it moves with no word of it, and on the side it opened on: it is shorter
  // once the way is open, and would jump over the row.
  const row = useRef<HTMLSpanElement>(null);
  const anchor = useCallback(() => row.current?.closest("[data-port-row]") ?? row.current, []);
  const popup = useRef<HTMLDivElement>(null);
  const [side, setSide] = useState<"top" | "bottom">("bottom");
  const stay = () => setSide(popup.current?.dataset.side === "top" ? "top" : "bottom");
  const several = usePlacementOn();
  const qc = useQueryClient();
  const broken = unreached(port) && (port.via ?? SERVER) === via;
  const servers = usePortServers(of?.resourceId, port.kind, port.port, open && several && broken && !moving);
  const [again, setAgain] = useState(false);
  const tryAgain = () => {
    if (!of) return;
    setAgain(true);
    void qc
      .fetchQuery(portServersQuery(of.resourceId, port.kind, port.port, true))
      .catch(() => {})
      .finally(() => setAgain(false));
  };
  const here = servers.data?.items.find((s) => s.current);
  const ways = servers.data && choicesOf(servers.data, port.kind, true);
  /** The ways below are the second choice: folded, so the buttons stand out. */
  const fold = several && (!ways || usable(ways.proxy) || usable(ways.run));
  const home = servers.data?.items.find((s) => s.runsHere);
  const opening = !broken && (staged || (port.via ?? SERVER) !== via || port.state === "starting");
  const pick = async (to: To, ask = false) => {
    stay();
    const ok = !!of && (await (ask ? askProxy(of, to, true, at) : proxyThrough(of, to)));
    if (ok) onVia?.(to.id);
    return ok;
  };
  const [AppIcon, appTone, app] = APP[port.appState ?? "listening"];
  const cloudflare = port.state === "proxied";
  const viaName = port.viaName ?? "this server";
  /** It runs where the port opens, so there is nothing in between. */
  const atHome = via !== SERVER && home?.id === via;
  const middle =
    moving || atHome
      ? undefined
      : port.via || via !== SERVER
        ? { icon: broken && here?.state === "offline" ? ServerOff : Server, label: broken || port.via ? viaName : "…", bad: broken }
        : !broken
          ? undefined
          : cloudflare
            ? { icon: Cloud, label: "Cloudflare", bad: true }
            : { icon: BrickWall, label: "Firewall", bad: true };
  const title = moving ? `Switching to ${moving.toName}` : staged ? "Waits for your next deploy" : broken ? "Nobody can connect to this port" : opening ? "Opening the port" : port.state === "listening" ? "People can connect now" : "The way is open";
  return (
    <Popover.Root
      open={open}
      onOpenChange={(o, d) => {
        if (!o && (asking() || inMenu(d.event.target) || inMenu((d.event as FocusEvent).relatedTarget) || inMenu(document.activeElement))) return d.cancel();
        if (o) setSide("bottom");
        onOpenChange(o);
      }}
    >
      <RowState ref={row} word={word} tone={tone} tip="Click to see why, and how to fix it." open={open} trigger={Popover.Trigger} className={className} />
      <Popover.Portal>
        <Popover.Positioner anchor={anchor} side={side} align="start" sideOffset={6} collisionPadding={12} sticky className={cn("z-50", (!broken || moving) && "transition-transform duration-250 ease-out motion-reduce:transition-none")}>
          <Popover.Popup ref={popup} className={popupClass}>
            <div className="flex items-center gap-2">
              <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                <Popover.Title className="font-display text-sm text-fg">{title}</Popover.Title>
                <span className="truncate font-mono text-2xs text-fg-muted select-all" title={at}>
                  {at}
                </span>
              </div>
              {!broken && !opening && !moving && <CopyButton text={at} what="address" />}
            </div>

            <div className="flex flex-col gap-2 rounded-sm bg-bg/60 px-3 py-2.5">
              <Picture middle={middle} end={moving ? moving.toName : home && home.id !== SERVER ? home.name : "This server"} cut={broken && !moving ? (port.via ? 0 : 1) : undefined} flows={opening || !!moving} />
              {!moving && <Popover.Description className="text-pretty text-fg-muted">
                {staged
                    ? "Other changes to this service's ports wait too. Deploy them, and it opens."
                    : !broken
                      ? opening
                        ? "This takes a few seconds."
                        : port.state !== "listening" && port.message
                          ? port.message
                          : port.via
                          ? atHome
                            ? `They come in at ${viaName}, where it runs.`
                            : `They come in through ${viaName}.`
                          : "They come in at this server."
                      : port.via
                        ? here?.reason && here.state !== "not_reached"
                          ? `${here.reason}.`
                          : `Nobody gets to ${viaName} on this port.`
                        : cloudflare
                          ? "The name leads to Cloudflare, which passes on websites only."
                          : "A firewall or router in front of this server stops them."}
              </Popover.Description>}
            </div>

            {moving ? (
              <div className="flex min-h-6 items-center gap-2 text-fg-muted">
                <SpinnerFill size={12} />
                <Popover.Description className="min-w-0 flex-1 text-pretty">{moving.message}</Popover.Description>
                <Button size="xs" onClick={go(() => showSwitch(moving))}>
                  Show
                </Button>
              </div>
            ) : (
              broken && (
                <>
                  {several && of ? (
                    <Elsewhere
                      kind={port.kind}
                      answer={servers.data}
                      error={servers.error}
                      trying={servers.isFetching || again}
                      stuck
                      data={!!data}
                      blocked={blocked}
                      onAgain={tryAgain}
                      onProxy={(to) => pick(to)}
                      onRun={(to) => {
                        stay();
                        return switchTo(of, to, service);
                      }}
                    />
                  ) : (
                    of && <SecondServer />
                  )}

                  <div className={cn(card, "flex shrink-0 flex-col divide-y divide-line/60")}>
                    {addresses && (
                      <Way
                        icon={Cable}
                        title={addresses.made ? "Use its HTTP address" : "Make an HTTP address"}
                        action={
                          <Tip content={addresses.blocked} disabled={!addresses.blocked || !!addresses.made}>
                            <span className="flex">
                              <Button size="xs" variant={fold ? "secondary" : "primary"} disabled={!!addresses.blocked && !addresses.made} onClick={go(addresses.open)}>
                                {addresses.made ? `Show ${plural(addresses.made, "address", "addresses")}` : "Make one"}
                              </Button>
                            </span>
                          </Tip>
                        }
                      >
                        Works at once. People connect with Kild TCP.
                      </Way>
                    )}
                    {!cloudflare ? (
                      <Way icon={BrickWall} title={!port.via ? "Or let people in here" : here?.state === "offline" ? `Or bring ${viaName} back` : `Or let people in at ${viaName}`} fold={fold}>
                        {here?.fix ? `${here.fix}.` : port.message}
                        {here?.command && <Command text={here.command} on={here.on} />}
                        {!port.via && <p>If you let only some addresses in on purpose, all is well.</p>}
                      </Way>
                    ) : port.nameShared ? (
                      <Way
                        icon={Signpost}
                        title="Or give ports a name of their own"
                        fold={fold}
                        action={
                          <Button size="xs" onClick={go(() => void navigate({ to: "/settings", hash: "ui.forms.domains.tcp_host" }))}>
                            Set the name
                          </Button>
                        }
                      >
                        <Steps
                          steps={[
                            <>
                              In Cloudflare, add an <b>A</b> record for the new name with this server's IP address, proxy off (<b>DNS only</b>).
                            </>,
                            "Set that name in Kild.",
                            <>
                              Let port <b className="tabular">{port.port}</b> through your router or firewall.
                            </>,
                          ]}
                        />
                      </Way>
                    ) : (
                      <Way icon={Signpost} title={addresses || several ? "Or point the name at this server" : "Point the name at this server"} fold={fold}>
                        <Steps
                          steps={[
                            <>
                              In Cloudflare, give <span className="font-mono text-fg [overflow-wrap:anywhere] select-all">{name}</span> an <b>A</b> record with this server's IP address, proxy off (<b>DNS only</b>).
                            </>,
                            <>
                              Let port <b className="tabular">{port.port}</b> through your router or firewall.
                            </>,
                          ]}
                        />
                      </Way>
                    )}
                  </div>
                </>
              )
            )}

            <div className="flex min-h-6 shrink-0 items-center gap-1.5 text-fg-muted">
              {broken && !moving ? (
                <>
                  <AppIcon size={13} className={cn("shrink-0", appTone)} aria-hidden />
                  <Tip content={port.appMessage} disabled={!port.appMessage}>
                    <span className="min-w-0 flex-1 truncate">{app}</span>
                  </Tip>
                </>
              ) : (
                <span className="min-w-0 flex-1" />
              )}
              <DocsLink href={several ? "/guides/ports-through-another-server/" : "/guides/tcp-over-https/#names-behind-cloudflare"} />
              {onTest && !moving && (
                <Button size="xs" variant="ghost" icon={Activity} onClick={go(onTest)}>
                  Test
                </Button>
              )}
              {!broken && !moving && via !== SERVER && of && !atHome && (
                <Button size="xs" variant="ghost" icon={Undo2} disabled={!!blocked} onClick={() => pick({ id: SERVER, name: "this server" }, true)}>
                  Open here again
                </Button>
              )}
            </div>
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}

const card = "rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]";

interface StopAt {
  icon: LucideIcon;
  label: string;
  bad?: boolean;
}

/** The way of a connection: people, what is in between, and where the service runs. cut: the stretch nobody gets past. */
export function Picture({ middle, end, cut, flows }: { middle?: StopAt; end: string; cut?: 0 | 1; flows?: boolean }) {
  return (
    <div className="flex items-start" aria-hidden>
      <Stop icon={Users} label="People" />
      <Stretch cut={cut === 0} flows={flows} />
      {middle && (
        <>
          <Stop {...middle} />
          <Stretch cut={cut === 1} flows={flows} />
        </>
      )}
      <Stop icon={Server} label={end} />
    </div>
  );
}

/** One place on the way. What is there changes in its place. */
function Stop({ icon: Icon, label, bad }: StopAt) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <span className="relative flex w-16 flex-col items-center text-2xs text-fg-muted">
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={`${label}:${bad ? "bad" : ""}`}
          className="flex w-full flex-col items-center gap-1"
          initial={{ opacity: 0, scale: reduce ? 1 : 0.9 }}
          animate={{ opacity: 1, scale: 1 }}
          exit={{ opacity: 0, scale: reduce ? 1 : 0.94, transition: { duration: 0.12 } }}
          transition={spring}
        >
          <span className={cn("grid size-7 place-items-center rounded-full", bad ? "bg-danger/12 text-danger" : "bg-tint/[0.08] text-fg")}>
            <Icon size={14} />
          </span>
          <span className="max-w-full truncate">{label}</span>
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

/** The line between two places: broken, whole, or with something on its way. */
function Stretch({ cut, flows }: { cut: boolean; flows?: boolean }) {
  const spring = useSpring("gentle");
  const pop = useSpring("bouncy");
  const reduce = useReduce();
  const fade = { initial: { opacity: 0 }, animate: { opacity: 1 }, exit: { opacity: 0, transition: { duration: 0.12 } } };
  return (
    <span className="relative mt-3.5 h-px flex-1">
      <AnimatePresence initial={false}>
        {cut ? (
          <motion.span key="cut" {...fade} className="absolute inset-x-0 top-0 border-t border-dashed border-danger/60">
            <motion.span initial={{ scale: reduce ? 1 : 0.9 }} animate={{ scale: 1 }} transition={pop} className="absolute top-0 left-1/2 -mt-[7px] -ml-[7px]">
              <X size={14} className="rounded-full bg-overlay p-px text-danger" />
            </motion.span>
          </motion.span>
        ) : (
          <motion.span
            key="whole"
            initial={reduce ? { opacity: 0 } : { opacity: 0, scaleX: 0.1 }}
            animate={{ opacity: 1, scaleX: 1 }}
            exit={fade.exit}
            transition={spring}
            className="absolute inset-0 origin-left overflow-hidden bg-line-strong"
          >
            {flows && <span className="k-indeterminate text-accent" />}
          </motion.span>
        )}
      </AnimatePresence>
    </span>
  );
}

function Way({ icon: Icon, title, action, fold = false, children }: { icon: LucideIcon; title: string; action?: ReactNode; /** Only its title, until somebody wants it. */ fold?: boolean; children: ReactNode }) {
  const [open, setOpen] = useState(false);
  const spring = useSpring("snappy");
  const shown = !fold || open;
  return (
    <section className="grid grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-x-2 p-2.5">
      <Icon size={14} className="text-fg-subtle" aria-hidden />
      <h4 className="flex min-h-6 items-center font-medium text-fg">
        {fold ? (
          <button type="button" aria-expanded={open} onClick={() => setOpen(!open)} className="flex min-w-0 flex-1 items-center gap-1 rounded-xs text-left k-ring">
            <span className="min-w-0 truncate">{title}</span>
            <motion.span animate={{ rotate: open ? 90 : 0 }} transition={spring} className="inline-flex text-fg-subtle">
              <ChevronRight size={13} aria-hidden />
            </motion.span>
          </button>
        ) : (
          title
        )}
      </h4>
      <span className="flex items-center">{shown && action}</span>
      <AnimatePresence initial={false}>
        {shown && (
          <motion.div key="body" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="col-span-2 col-start-2 overflow-hidden">
            <div className="flex flex-col gap-1.5 pt-1 leading-[18px] text-pretty text-fg-muted [&_b]:font-medium [&_b]:text-fg">{children}</div>
          </motion.div>
        )}
      </AnimatePresence>
    </section>
  );
}

function Steps({ steps }: { steps: ReactNode[] }) {
  return (
    <ol className="flex flex-col gap-1">
      {steps.map((s, i) => (
        // oxlint-disable-next-line react/no-array-index-key -- a fixed list
        <li key={i} className="flex gap-2">
          <span className="w-2 shrink-0 text-fg-subtle tabular">{i + 1}</span>
          <span className="min-w-0">{s}</span>
        </li>
      ))}
    </ol>
  );
}
