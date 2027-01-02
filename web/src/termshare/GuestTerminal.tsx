// A guest's terminal filling the tab: a slim bar (what it runs in, who shared
// it, the time left, Leave) over the same terminal and socket protocol the
// Shell tab has. A dropped connection and a reload come back to the same shell.
// When it is over, what was on the screen stays readable under a card that
// says why, in the server's words.
import { ClipboardPaste, Clock, Copy, Eraser, LogOut, MonitorUp, Plug, Power, RotateCcw, TextSelect, TriangleAlert, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { countdown, durationWords } from "@/access/logic";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copyText } from "@/panel/CopyButton";
import { parseDelays, terminalSetting } from "@/shell-tab/config";
import { ShellSession, type ShellSnapshot } from "@/shell-tab/protocol";
import { openTerminal, takeKeyboard, type TerminalView } from "@/shell-tab/terminal";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { isMac } from "@/ui/kbd";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerAtom, SpinnerTrace } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { GUEST_SOCKET, guestSocket, termShareApi, type TerminalJoined } from "./api";
import { LiveDot, useNow } from "./SharedList";

/**
 * The part of the page the on-screen keyboard leaves, on phones where it covers the page. iOS also moves
 * what is seen down the page then, so the top counts too, or the bar with the time and Leave is out of sight.
 */
function useVisiblePart() {
  const [height, setHeight] = useState<number>();
  const [top, setTop] = useState(0);
  useEffect(() => {
    const v = window.visualViewport;
    if (!v) return;
    const on = () => {
      const h = Math.round(v.height * v.scale); // zoomed in, less is seen of a page that has as much room as before
      setHeight(h);
      setTop(v.scale < 1.01 && h < window.innerHeight - 1 ? v.offsetTop : 0); // iOS 26 can keep an offset when the keyboard is gone
    };
    v.addEventListener("resize", on);
    v.addEventListener("scroll", on);
    return () => {
      v.removeEventListener("resize", on);
      v.removeEventListener("scroll", on);
    };
  }, []);
  return height ? { height, top } : undefined;
}

export function GuestTerminal({ joined: j, token, from, onAgain }: { joined: TerminalJoined; token: string; from?: DOMRect; onAgain(): void }) {
  const host = useRef<HTMLDivElement>(null);
  const [view, setView] = useState<TerminalView | null>(null);
  const [session, setSession] = useState<ShellSession | null>(null);
  const [snap, setSnap] = useState<ShellSnapshot>({ phase: "connecting", resumed: false, attempt: 0 });
  const [bootError, setBootError] = useState<string | null>(null);
  const [again, setAgain] = useState(false);
  const part = useVisiblePart();
  const gentle = useSpring("gentle");
  const reduce = useReduce();

  useEffect(() => {
    if (!host.current) return;
    // Its own element per mount: a StrictMode remount must not share one with a terminal still initialising.
    const el = document.createElement("div");
    el.className = "absolute inset-0";
    host.current.append(el);
    let alive = true;
    let s: ShellSession | null = null;
    let v: TerminalView | null = null;
    void (async () => {
      try {
        const [factory, t] = await Promise.all([
          guestSocket(),
          openTerminal(el, {
            fontSize: terminalSetting("ui.terminal.font_size"),
            lineHeight: terminalSetting("ui.terminal.line_height"),
            scrollback: terminalSetting("ui.terminal.scrollback"),
            cursorBlink: terminalSetting("ui.terminal.cursor_blink"),
            renderer: terminalSetting("ui.terminal.renderer") === "webgl" ? "webgl" : "dom",
            label: `Terminal in ${j.service}`,
            onData: (d) => s?.send(d),
            onResize: (c, r) => s?.resize(c, r),
          }),
        ]);
        v = t;
        if (!alive) return t.dispose();
        setView(t);
        s = new ShellSession({
          resourceId: "",
          path: GUEST_SOCKET,
          auth: j.sessionToken,
          factory,
          cols: t.cols,
          rows: t.rows,
          delays: parseDelays(terminalSetting("ui.terminal.reconnect_delays")),
          window: terminalSetting("ui.terminal.reconnect_window"),
          ping: terminalSetting("ui.terminal.ping_interval"),
          onOutput: (b) => t.write(b),
          onTruncated: () => t.write("\r\n\x1b[2m… older output was dropped while you were away …\x1b[0m\r\n"),
          onChange: (x) => alive && setSnap(x),
        });
        setSession(s);
        s.connect();
        takeKeyboard(el, t);
      } catch (e) {
        if (alive) setBootError(e instanceof Error ? e.message : String(e));
      }
    })();
    return () => {
      alive = false;
      s?.dispose(); // the shell waits for terminal.reconnect_grace: a reload comes back to it
      v?.dispose();
      el.remove();
    };
  }, [j.sessionToken, j.service]);

  const over = snap.phase === "ended" || snap.phase === "closed";
  const running = snap.phase === "open" || snap.phase === "reconnecting";

  useEffect(() => {
    document.title = `${over ? "Ended · " : ""}${j.service} · Shared terminal · Kild`;
  }, [over, j.service]);

  // Ctrl+W deletes a word in a shell and closes a tab in a browser, and a guest's shell does not come back.
  useEffect(() => {
    if (!running) return;
    const ask = (e: BeforeUnloadEvent) => e.preventDefault();
    window.addEventListener("beforeunload", ask);
    return () => window.removeEventListener("beforeunload", ask);
  }, [running]);

  // Over: offer the link again only while it would still open something.
  useEffect(() => {
    if (!over) return;
    let alive = true;
    termShareApi.look(token).then(
      (i) => alive && setAgain(i.state === "ready"),
      () => {}, // the card already says what happened; asking whoever made the link is what is left
    );
    return () => void (alive = false);
  }, [over, token]);

  const leave = async () => {
    if (await confirm({ title: "Leave this terminal?", body: "The shell and everything running in it are stopped, and it can't be opened again without a use of the link.", confirmLabel: "Leave", danger: true })) session?.end();
    else view?.focus();
  };
  const copy = async () => {
    const text = view?.selection();
    if (!text) return toast({ title: "Nothing selected", description: "Drag over the output to select it, or use Select all.", tone: "info" });
    await copyText(text, "the selection");
  };
  const paste = async () => {
    try {
      const text = await navigator.clipboard.readText();
      if (text) session?.send(text);
      view?.focus();
    } catch {
      toast({ title: "Couldn't paste", description: `The browser blocked reading the clipboard. Allow it in the site settings, or press ${isMac ? "⌘V" : "Ctrl+V"} inside the terminal.`, tone: "danger" });
    }
  };
  const copyAll = async () => {
    await view?.selectAll();
    const text = view?.selection();
    if (text && (await copyText(text, "the output"))) toast({ title: "Output copied", tone: "success", duration: 1800 });
  };
  const menu = (): MenuEntry[] => [
    { kind: "item", label: "Copy", icon: Copy, shortcut: isMac ? ["mod", "c"] : ["ctrl", "shift", "c"], disabled: view?.selection() ? false : "Select some output first", onSelect: () => void copy() },
    { kind: "item", label: "Paste", icon: ClipboardPaste, shortcut: isMac ? ["mod", "v"] : ["ctrl", "shift", "v"], disabled: snap.phase === "open" ? false : "Not connected", onSelect: () => void paste() },
    { kind: "item", label: "Select all", icon: TextSelect, onSelect: () => void view?.selectAll() },
    { kind: "item", label: "Clear", icon: Eraser, onSelect: () => (view?.clear(), session?.send("\x0c"), view?.focus()) },
    { kind: "separator" },
    { kind: "item", label: "Leave…", icon: LogOut, danger: true, disabled: running ? false : "The session is over", onSelect: () => void leave() },
  ];
  const onContextMenu = useContextMenu(menu);
  const onKeyDownCapture = (e: KeyboardEvent) => {
    if (isMac || !e.ctrlKey || !e.shiftKey || e.altKey) return;
    const k = e.key.toLowerCase();
    if (k !== "c" && k !== "v") return;
    e.preventDefault();
    e.stopPropagation();
    void (k === "c" ? copy() : paste());
  };

  const grow = from && !reduce;
  return (
    <>
      {/* The card's colour around the little terminal, so the growing one has an edge to be seen against. */}
      {grow && <motion.div aria-hidden initial={{ opacity: 0 }} animate={{ opacity: 1 }} transition={{ duration: 0.12 }} className="fixed inset-0 bg-surface-2" />}
      <motion.div
        initial={grow ? { clipPath: `inset(${from.top}px ${window.innerWidth - from.right}px ${window.innerHeight - from.bottom}px ${from.left}px round 16px)` } : { opacity: from ? 0 : 1 }}
        animate={grow ? { clipPath: "inset(0px 0px 0px 0px round 0px)" } : { opacity: 1 }}
        transition={gentle}
        className="fixed inset-x-0 top-0 flex h-dvh flex-col bg-bg"
        style={part}
      >
        <header className="flex h-11 shrink-0 items-center gap-2.5 border-b border-line/60 pr-2 pl-3.5">
          <LiveDot tone={snap.phase === "open" ? "live" : over ? "idle" : "away"} />
          <p className="flex min-w-0 flex-1 items-baseline gap-2 max-sm:flex-col max-sm:gap-0">
            <span className="max-w-[60%] shrink-0 truncate font-display text-[14px] font-semibold text-fg max-sm:max-w-full max-sm:leading-4">{j.service}</span>
            <span className="min-w-0 truncate text-xs text-fg-subtle max-sm:max-w-full max-sm:text-2xs">shared by {j.maker}</span>
          </p>
          <TimeLeft endsMs={snap.endsMs ?? Date.parse(j.endsAt)} warnMs={snap.warnMs ?? 0} running={!over} />
          <Button size="sm" icon={LogOut} onClick={leave} disabled={!running}>
            Leave
          </Button>
        </header>
        <main className="k-term relative min-h-0 flex-1 overflow-hidden">
          {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the terminal's own menu and copy keys */}
          <div ref={host} className="absolute inset-0" onContextMenu={onContextMenu} onKeyDownCapture={onKeyDownCapture} data-testid="guest-terminal" />
          <Over snap={snap} bootError={bootError} again={again} onAgain={onAgain} onResume={() => session?.resume()} onCopyAll={view ? copyAll : undefined} />
        </main>
        <TouchKeys off={snap.phase !== "open"} send={(d) => session?.send(view?.appCursor?.() ? d.replace("\x1b[", "\x1bO") : d)} />
      </motion.div>
    </>
  );
}

function TimeLeft({ endsMs, warnMs, running }: { endsMs: number; warnMs: number; running: boolean }) {
  const now = useNow();
  const left = Math.max(0, endsMs - now);
  const soon = running && left > 0 && left <= warnMs;
  // Said once, by what is left when it is said: a session can be shorter than the warning.
  const warned = useRef(false);
  useEffect(() => {
    if (!soon || warned.current) return;
    warned.current = true;
    toast({ id: "term-soon", tone: "info", title: `${left < 60_000 ? "Less than a minute" : durationWords(Math.round(left / 60_000) * 60)} left`, description: "Then the shell is stopped, with everything running in it. Save what you need." });
  }, [soon, left]);
  return (
    <Tip content={running ? `The session ends at ${new Date(endsMs).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}` : undefined}>
      <span role="timer" aria-label="Time left" className={cn("flex shrink-0 items-center gap-1.5 text-xs transition-colors duration-300", soon ? "text-warning" : "text-fg-muted")}>
        <Clock size={13} aria-hidden />
        <span className="min-w-[5ch] text-right font-mono tabular-nums">{running ? (left ? countdown(left) : "00:00") : "Over"}</span>
      </span>
    </Tip>
  );
}

/** Keys a phone's keyboard does not have. */
const KEYS: [string, string, string][] = [
  ["Esc", "\x1b", "Escape"], ["Tab", "\t", "Tab"], ["^C", "\x03", "Control C"], ["^D", "\x04", "Control D"],
  ["↑", "\x1b[A", "Up"], ["↓", "\x1b[B", "Down"], ["←", "\x1b[D", "Left"], ["→", "\x1b[C", "Right"],
];

function TouchKeys({ off, send }: { off: boolean; send(d: string): void }) {
  return (
    <div role="toolbar" aria-label="Terminal keys" className="hidden shrink-0 gap-1 border-t border-line/60 px-1.5 pt-1.5 pb-[max(6px,env(safe-area-inset-bottom))] pointer-coarse:flex">
      {KEYS.map(([label, data, name]) => (
        <button
          key={label}
          type="button"
          aria-label={name}
          disabled={off}
          onPointerDown={(e) => e.preventDefault()} // the keyboard stays open
          onClick={() => send(data)}
          className="k-ring h-10 min-w-0 flex-1 rounded-sm bg-surface-2 font-mono text-[13px] text-fg-muted shadow-[0_0_0_1px_var(--color-line)] outline-none transition-[background-color,scale,opacity] duration-[calc(120ms*var(--k-dur,1))] ease-out select-none active:scale-[0.92] active:bg-surface-3 disabled:opacity-40"
        >
          {label}
        </button>
      ))}
    </div>
  );
}

const WHY: Record<string, LucideIcon> = { claimed: MonitorUp, time_up: Clock, max_duration: Clock, closed: LogOut };

function Over({ snap, bootError, again, onAgain, onResume, onCopyAll }: { snap: ShellSnapshot; bootError: string | null; again: boolean; onAgain(): void; onResume(): void; onCopyAll?(): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  let key: string = snap.phase;
  let node: ReactNode = null;
  if (bootError) {
    key = "boot";
    node = (
      <Card icon={TriangleAlert} title="The terminal couldn't start" text={`${bootError}. This browser may block WebAssembly, which the terminal needs. Allow it, or open the link in another browser; this page can be reloaded without using the link up.`}>
        <Button size="sm" variant="primary" icon={RotateCcw} onClick={() => location.reload()}>
          Reload
        </Button>
      </Card>
    );
  } else if (snap.phase === "connecting") {
    node = (
      <div className="flex items-center gap-2.5 text-[13px] text-fg-muted">
        <SpinnerTrace size={18} className="text-building" />
        Opening the terminal…
      </div>
    );
  } else if (snap.phase === "reconnecting") {
    node = (
      <div className="flex items-center gap-2.5 rounded-full bg-overlay px-3 py-1.5 text-[12px] text-fg-muted shadow-pop">
        <SpinnerAtom size={14} className="text-restarting" />
        {snap.startedMs ? "Reconnecting, your shell is still there" : "Connecting…"}
        <button type="button" className="k-ring rounded-xs text-accent outline-none hover:underline" onClick={onResume}>
          Retry now
        </button>
      </div>
    );
  } else if (snap.phase === "detached") {
    node = (
      <Card icon={Plug} title="Open in another tab" text="This terminal went on in another tab or window of yours. Only one at a time is connected to it.">
        <Button size="sm" variant="primary" onClick={onResume} autoFocus>
          Use it here
        </Button>
      </Card>
    );
  } else if (snap.phase === "error") {
    // No answer at all has no words of the server; everything else is said in them.
    const lost = !!snap.startedMs && snap.problem?.code === "reconnect_timeout";
    node = (
      <Card icon={TriangleAlert} title={lost ? "Lost the connection" : (snap.problem?.title ?? "Couldn't connect")} text={(!lost && snap.problem?.detail) || "The server did not answer for a while. Check your network, then reconnect: the shell waits a little for you."}>
        <Button size="sm" variant="primary" icon={RotateCcw} onClick={onResume} autoFocus>
          Reconnect
        </Button>
      </Card>
    );
  } else if (snap.phase === "ended" || snap.phase === "closed") {
    const p = snap.problem ?? (snap.phase === "closed" ? { title: "You left the terminal", detail: "The connection was down at that moment, so the shell stops by itself a little later." } : { title: "The session has ended", detail: "To go on, open the link again if it has uses left, or ask the person who invited you for a new one." });
    node = (
      <Card icon={WHY[snap.reason ?? ""] ?? Power} title={p.title} text={p.detail ?? ""} focus>
        {again && (
          <Button size="sm" variant="primary" onClick={onAgain}>
            Open a new session
          </Button>
        )}
        {onCopyAll && (
          <Button size="sm" variant="ghost" icon={Copy} onClick={onCopyAll}>
            Copy the output
          </Button>
        )}
      </Card>
    );
  }
  return (
    <AnimatePresence>
      {node && (
        <motion.div
          key={key}
          initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.96, y: 6 }}
          animate={{ opacity: 1, scale: 1, y: 0 }}
          exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.12 } }}
          transition={spring}
          className={cn("pointer-events-none absolute inset-0 grid place-items-center p-5", snap.phase === "reconnecting" ? "items-start pt-3" : snap.phase !== "connecting" && "bg-bg/70 backdrop-blur-[2px]")}
        >
          <div className="pointer-events-auto grid min-w-0 justify-items-center">{node}</div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function Card({ icon: Icon, title, text, focus, children }: { icon: LucideIcon; title: string; text: string; focus?: boolean; children?: ReactNode }) {
  const box = useRef<HTMLDivElement>(null);
  // Out of the dead terminal, so Tab works again; not onto a button, or an Enter meant for the shell presses it.
  useEffect(() => {
    if (focus) box.current?.focus();
  }, [focus]);
  return (
    <div ref={box} tabIndex={-1} role="alert" className="flex w-[min(400px,100%)] flex-col items-center gap-3 rounded-xl bg-overlay p-6 text-center shadow-float outline-none">
      <span className="grid size-11 place-items-center rounded-full bg-tint/[0.06] text-fg-muted">
        <Icon size={20} strokeWidth={1.8} aria-hidden />
      </span>
      <div className="flex flex-col gap-1.5">
        <h2 className="font-display text-base font-semibold text-balance break-words text-fg">{title}</h2>
        <p className="text-[13px] text-pretty text-fg-muted">{text}</p>
      </div>
      <div className="mt-1 flex flex-wrap justify-center gap-2">{children}</div>
    </div>
  );
}
