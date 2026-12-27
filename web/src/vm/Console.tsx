// The machine's serial console: the Shell tab's socket protocol and terminal
// emulator (ShellSession, openTerminal) on the machine's own shell route. One
// console for everybody: whoever opens it sees the last lines and types into
// the same, so it says so below. It reconnects by itself when the machine
// starts again, and while there is nothing to connect to it says why.
// It does not take the focus: a click on a card opens it, and the canvas'
// shortcuts must not end up in a system.
import { Copy, Eraser, Info, MonitorOff, Play, PlugZap, RotateCcw, Rocket, Terminal, TextSelect, Users, WifiOff } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { runAction } from "@/actions/registry";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { bootLabel, bootProgress } from "@/lib/pull-format";
import { usePull } from "@/live/pull";
import { copyText } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { SettingText } from "@/settings/SettingLink";
import { shellApi } from "@/shell-tab/api";
import { parseDelays, terminalSetting } from "@/shell-tab/config";
import { ShellSession, type ShellSnapshot } from "@/shell-tab/protocol";
import { openTerminal, type TerminalView } from "@/shell-tab/terminal";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerAtom, SpinnerClassic, SpinnerTrace } from "@/ui/spinners";
import { awayWhy, GUIDE, systemName, type Machine } from "./logic";
import { consoleCommand, forceOff, start } from "./ops";
import { Quiet } from "./parts";
import { rereadVM, useMachine } from "./queries";

const KEY = "kild.vm.sessions";
/** One session per machine and boot: a machine that started again has a new console. */
function remembered(boot: string): string | undefined {
  try {
    return (JSON.parse(sessionStorage.getItem(KEY) ?? "{}") as Record<string, string>)[boot];
  } catch {
    return undefined;
  }
}
function remember(boot: string, session: string | undefined) {
  try {
    const m = JSON.parse(sessionStorage.getItem(KEY) ?? "{}") as Record<string, string>;
    if (session) m[boot] = session;
    else delete m[boot];
    sessionStorage.setItem(KEY, JSON.stringify(m));
  } catch {
    // storage off: the console opens anew after a reload
  }
}

const link = "k-ring rounded-[3px] text-accent underline-offset-2 hover:underline";
export const GuideLink = ({ to, children }: { to: string; children: ReactNode }) => (
  <a href={`${GUIDE}#${to}`} target="_blank" rel="noreferrer" className={link}>
    {children}
  </a>
);

export function Console({ envId, id }: { envId: string; id: string }) {
  const { r, v, m } = useMachine(envId, id);
  // The view follows the deployment by a moment: there is a console once it says so too.
  const up = m.on && !!v && (v.state === "running" || v.state === "starting" || v.state === "stopping");
  // A stop leaves the lines below where they are: it may be ignored.
  const settled = m.state === "running" || m.state === "stopping";
  return (
    <div className="flex h-full flex-col gap-2.5">
      <div className="k-term relative min-h-0 flex-1 overflow-hidden rounded-[12px] bg-bg shadow-[0_0_0_1px_var(--color-line)]">
        {up && <Live key={`${id}:${v.startedAt ?? ""}`} boot={`${id}:${v.startedAt ?? ""}`} envId={envId} id={id} name={r?.name ?? "the machine"} busy={m.state === "restarting" || m.state === "stopping"} />}
        <Away envId={envId} id={id} m={m} show={!up} />
      </div>
      {/* Always the same first line, so nothing below the console moves when the machine changes state. */}
      <div className="flex shrink-0 flex-col gap-1.5 pb-1">
        <Quiet icon={Users}>
          One console, shared by everyone who opens it. Press Enter for the login prompt, and sign out (<code className="font-mono">exit</code>) before you leave.
        </Quiet>
        {up && settled && !v.address && (
          <Quiet icon={WifiOff}>
            It has no address, so nothing reaches it over the network. The console works without one: <code className="font-mono">ip a</code> shows its network card. <GuideLink to="it-has-no-address">Why this happens</GuideLink>
          </Quiet>
        )}
        {up && settled && !v.agent && v.cloudInit?.status !== "running" && (
          <Quiet icon={PlugZap}>
            Its guest agent does not answer, so <code className="font-mono">kild exec</code> does not work and snapshots are as after a power cut. If the system just started, wait a moment. Else install it on the console, on Debian and Ubuntu with <code className="font-mono">sudo apt install incus-agent</code>.
          </Quiet>
        )}
        {v?.note && (
          <Quiet icon={Info}>
            <SettingText text={v.note} />
          </Quiet>
        )}
      </div>
    </div>
  );
}

function Live({ envId, id, boot, name, busy }: { envId: string; id: string; boot: string; name: string; busy: boolean }) {
  const host = useRef<HTMLDivElement>(null);
  const [view, setView] = useState<TerminalView | null>(null);
  const [session, setSession] = useState<ShellSession | null>(null);
  const [snap, setSnap] = useState<ShellSnapshot>({ phase: "connecting", resumed: false, attempt: 0 });
  const [bootError, setBootError] = useState<string | null>(null);

  useEffect(() => {
    if (!host.current) return;
    const el = document.createElement("div");
    el.className = "absolute inset-0";
    host.current.append(el);
    let alive = true;
    let s: ShellSession | null = null;
    let t: TerminalView | null = null;
    const had = document.activeElement;
    void (async () => {
      try {
        const [factory, term] = await Promise.all([
          shellApi.socket(),
          openTerminal(el, {
            fontSize: terminalSetting("ui.terminal.font_size"),
            lineHeight: terminalSetting("ui.terminal.line_height"),
            scrollback: terminalSetting("ui.terminal.scrollback"),
            cursorBlink: terminalSetting("ui.terminal.cursor_blink"),
            renderer: terminalSetting("ui.terminal.renderer") === "webgl" ? "webgl" : "dom",
            label: `Console of ${name}`,
            onData: (d) => s?.send(d),
            onResize: (c, rows) => s?.resize(c, rows),
            onSelect: (text) => {
              if (terminalSetting("ui.terminal.copy_on_select")) void navigator.clipboard?.writeText(text).catch(() => {});
            },
          }),
        ]);
        t = term;
        // The emulator takes the focus as it starts: give it back.
        if (el.contains(document.activeElement)) {
          (document.activeElement as HTMLElement).blur();
          if (had instanceof HTMLElement && had !== document.body) had.focus({ preventScroll: true });
        }
        if (!alive) return term.dispose();
        setView(term);
        s = new ShellSession({
          resourceId: id,
          factory,
          cols: term.cols,
          rows: term.rows,
          sessionId: remembered(boot),
          delays: parseDelays(terminalSetting("ui.terminal.reconnect_delays")),
          window: terminalSetting("ui.terminal.reconnect_window"),
          ping: terminalSetting("ui.terminal.ping_interval"),
          onOutput: (b) => term.write(b),
          onTruncated: () => term.write("\r\n\x1b[2m… older output was dropped while you were away …\x1b[0m\r\n"),
          onChange: (x) => {
            if (!alive) return;
            setSnap(x);
            if (x.phase === "open") remember(boot, x.sessionId);
            if (x.phase === "ended" || (x.phase === "connecting" && !x.sessionId)) remember(boot, undefined);
            // It ends with the machine: read what became of it (a poweroff inside sends no request here).
            if (x.phase === "ended" || x.phase === "error") rereadVM(envId, id);
          },
        });
        setSession(s);
        s.connect();
      } catch (e) {
        if (alive) setBootError(e instanceof Error ? e.message : String(e));
      }
    })();
    return () => {
      alive = false;
      s?.dispose();
      t?.dispose();
      el.remove();
    };
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- one terminal per machine and boot (its key)
  }, []);

  const again = () => {
    remember(boot, undefined);
    view?.clear();
    session?.restart();
    view?.focus();
  };
  const menu = (): MenuEntry[] => {
    const text = view?.selection();
    return [
      { kind: "item", label: "Copy", icon: Copy, disabled: text ? false : "Select some output first", onSelect: () => void copyText(text ?? "", "selection") },
      { kind: "item", label: "Select all", icon: TextSelect, onSelect: () => void view?.selectAll() },
      { kind: "item", label: "Clear", icon: Eraser, onSelect: () => (view?.clear(), view?.focus()) },
      { kind: "separator" },
      { kind: "item", label: "New connection", icon: RotateCcw, onSelect: again },
      { kind: "item", label: "Copy console command", icon: Terminal, onSelect: () => void copyText(consoleCommand(envId, id), "console command") },
    ];
  };
  const onContextMenu = useContextMenu(menu);

  let key: string = snap.phase;
  let body: ReactNode = null;
  if (bootError) {
    key = "boot";
    body = <Card title="The console couldn't open here" text={`${bootError}. This browser may block WebAssembly, which the terminal needs. Allow it or try another browser, then reload.`} />;
  } else if (busy) {
    // The last lines of the system going down stay readable behind it.
    key = "";
  } else if (snap.phase === "connecting") {
    body = (
      <Line>
        <SpinnerTrace size={16} className="text-building" />
        Opening the console…
      </Line>
    );
  } else if (snap.phase === "reconnecting") {
    body = (
      <Line pill>
        <SpinnerAtom size={14} className="text-restarting" />
        Reconnecting…
        <button type="button" className={link} onClick={() => session?.resume()}>
          Retry now
        </button>
      </Line>
    );
  } else if (snap.phase === "ended" || snap.phase === "error" || snap.phase === "detached") {
    const moved = snap.phase === "detached";
    body = (
      <Card
        title={moved ? "Open in another tab" : (snap.problem?.title ?? "The console closed")}
        text={moved ? "This connection moved to another tab of your browser." : (snap.problem?.detail ?? "The machine went off or started again. Its last lines stay above.")}
      >
        <Button size="sm" icon={RotateCcw} onClick={moved ? () => session?.resume() : again}>
          {moved ? "Take over" : "Connect again"}
        </Button>
      </Card>
    );
  }
  return (
    <>
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the terminal's own menu */}
      <div ref={host} className="absolute inset-0" onContextMenu={onContextMenu} data-testid="vm-console" />
      <Overlay id={key} top={snap.phase === "reconnecting"}>
        {body}
      </Overlay>
    </>
  );
}

/** What there is instead of a console, and the way to one. */
function Away({ envId, id, m, show }: { envId: string; id: string; m: Machine; show: boolean }) {
  const { r, q, v } = useMachine(envId, id);
  const pull = usePull(r?.status?.state === "deploying" ? r.status.deploymentId : undefined);
  let body: ReactNode;
  if (m.state === "none")
    body = (
      <Card icon={Rocket} title="Not made yet" text={`${r?.name ?? "The machine"} is staged in your draft. Deploy to make it: the first start downloads its system.`}>
        <Button size="sm" variant="primary" icon={Rocket} onClick={() => runAction("canvas.review")}>
          Review and deploy
        </Button>
      </Card>
    );
  else if (m.state === "off")
    body = (
      <Card icon={MonitorOff} title="The machine is off" text="Its disk keeps everything. It stays off until you start it.">
        <Button size="sm" variant="primary" icon={Play} onClick={() => start(envId, id)}>
          Start
        </Button>
      </Card>
    );
  else if (m.state === "failed" || m.state === "crashed")
    body = (
      <Card title={m.state === "failed" ? "It could not be deployed" : "It crashed"} text={r?.status?.message || "Its last deployment did not come up. The log of the deployment says why."}>
        <Button size="sm" onClick={() => runAction("service.deployments", { targets: [id], envId })}>
          Open deployments
        </Button>
      </Card>
    );
  else if (q.isError)
    body = (
      <Card title="Couldn't read the machine" text={errorText(q.error)}>
        <Button size="sm" icon={RotateCcw} onClick={() => q.refetch()}>
          Try again
        </Button>
      </Card>
    );
  else if (m.state === "unknown")
    body = (
      <Card title={m.hung ? "The machine does not answer" : "What runs it does not answer"} text={m.hung ? `${v?.message?.replace(/\.?$/, ". ") ?? ""}If its process hangs, force it off, which is like pulling the plug, and start it again.` : `The machine may be running all the same. ${awayWhy(v)}`}>
        <Button size="sm" icon={RotateCcw} onClick={() => q.refetch()}>
          Try again
        </Button>
        {m.hung && (
          <Button size="sm" icon={PlugZap} onClick={() => void forceOff(envId, id)}>
            Force off…
          </Button>
        )}
      </Card>
    );
  else
    body = (
      <Line>
        {m.state === "stopping" ? <SpinnerClassic size={16} /> : <SpinnerTrace size={16} progress={bootProgress(pull)} className="text-building" />}
        <span className="tabular">{m.state === "creating" ? (pull ? `${pull.phase === "downloading" ? `Downloading ${systemName(r?.source?.image)} · ` : ""}${bootLabel(pull)}` : "Creating the machine…") : m.state === "running" ? "Opening the console…" : m.label}</span>
      </Line>
    );
  return <Overlay id={m.state}>{show && body}</Overlay>;
}

function Overlay({ id, top, children }: { id: string; top?: boolean; children: ReactNode }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <AnimatePresence initial={false}>
      {children && (
        <motion.div
          key={id}
          initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.97, y: 4 }}
          animate={{ opacity: 1, scale: 1, y: 0 }}
          exit={{ opacity: 0, scale: 0.98 }}
          transition={spring}
          className={cn("pointer-events-none absolute inset-0 grid p-6", top ? "place-items-start justify-center pt-3" : "place-items-center bg-bg/70 backdrop-blur-[2px]")}
        >
          <div className="pointer-events-auto">{children}</div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function Line({ pill, children }: { pill?: boolean; children: ReactNode }) {
  return <div className={cn("flex items-center gap-2.5 text-[13px] text-fg-muted", pill && "rounded-full bg-surface px-3 py-1.5 text-xs shadow-pop")}>{children}</div>;
}

function Card({ icon: Icon, title, text, children }: { icon?: typeof Play; title: string; text: string; children?: ReactNode }) {
  return (
    <div className="flex max-w-80 flex-col items-center gap-2 rounded-lg bg-surface px-5 py-4 text-center shadow-float">
      {Icon && <Icon size={18} strokeWidth={1.75} className="text-fg-muted" aria-hidden />}
      <div className="font-display text-sm text-fg">{title}</div>
      <div className="max-h-40 overflow-y-auto text-[12.5px] break-words text-pretty text-fg-muted">
        <SettingText text={text} />
      </div>
      {children && <div className="mt-1 flex gap-2">{children}</div>}
    </div>
  );
}
