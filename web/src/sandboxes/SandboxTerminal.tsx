// A live terminal in a sandbox: the Shell tab's socket protocol and terminal
// emulator (ShellSession, openTerminal) on /v1/sandboxes/{id}/terminal. The
// session survives tab switches and dropped sockets for terminal.reconnect_grace.
// Open in a new tab (the button by the shell name, and the context menu) moves
// the session into a full-page terminal (TerminalPage.tsx): the new tab attaches
// to the same session, so this one shows "Opened in another tab" with Take over.
import { Eraser, ExternalLink, Play, Power, RotateCcw, TextSelect, Copy } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { shellApi } from "@/shell-tab/api";
import { parseDelays, terminalSetting } from "@/shell-tab/config";
import { ShellSession, type ShellSnapshot } from "@/shell-tab/protocol";
import { openTerminal, takeKeyboard, type TerminalView } from "@/shell-tab/terminal";
import { bootMode } from "@/app/boot";
import { confirmHere } from "@/peers/signin/again";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerAtom, SpinnerTrace } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { terminalPath } from "./api";

const KEY = "kild.sandbox.sessions";
function remembered(id: string): string | undefined {
  try {
    return (JSON.parse(sessionStorage.getItem(KEY) ?? "{}") as Record<string, string>)[id];
  } catch {
    return undefined;
  }
}
function remember(id: string, session: string | undefined) {
  try {
    const m = JSON.parse(sessionStorage.getItem(KEY) ?? "{}") as Record<string, string>;
    if (session) m[id] = session;
    else delete m[id];
    sessionStorage.setItem(KEY, JSON.stringify(m));
  } catch {
    // storage off: sessions just don't resume after a reload
  }
}

/** The full-page terminal of a sandbox, attaching to session when given (sandboxTerminalRoute). */
export function terminalPageUrl(projectId: string, envId: string, id: string, session?: string): string {
  const q = new URLSearchParams();
  if (session) q.set("session", session);
  if (bootMode() === "mock") q.set("mock", "1"); // the new tab has its own sessionStorage, where ?mock=1 sticks
  const e = encodeURIComponent;
  const qs = q.toString();
  return `/p/${e(projectId)}/e/${e(envId)}/sandboxes/${e(id)}/terminal${qs ? `?${qs}` : ""}`;
}

export function SandboxTerminal({
  id,
  name,
  path,
  popOut,
  sessionId,
  standalone,
  onSnapshot,
}: {
  id: string;
  name: string;
  /** The terminal's socket; default: a sandbox's. */
  path?: string;
  /** Where Open in a new tab goes: the sandbox's project and environment. Undefined: no such button. */
  popOut?: { projectId: string; envId: string };
  /** Attach to this session (handed over by Open in a new tab) instead of the one this tab remembers. */
  sessionId?: string;
  /** Fills its page: no rounded frame. */
  standalone?: boolean;
  onSnapshot?: (s: ShellSnapshot) => void;
}) {
  const host = useRef<HTMLDivElement>(null);
  const [view, setView] = useState<TerminalView | null>(null);
  const [session, setSession] = useState<ShellSession | null>(null);
  const [snap, setSnap] = useState<ShellSnapshot>({ phase: "connecting", resumed: false, attempt: 0 });
  const [bootError, setBootError] = useState<string | null>(null);
  const onSnap = useRef(onSnapshot);
  useEffect(() => {
    onSnap.current = onSnapshot;
  }, [onSnapshot]);

  useEffect(() => {
    if (!host.current) return;
    const el = document.createElement("div");
    el.className = "absolute inset-0";
    host.current.append(el);
    let alive = true;
    let s: ShellSession | null = null;
    let v: TerminalView | null = null;
    void (async () => {
      try {
        const [factory, t] = await Promise.all([
          shellApi.socket(),
          openTerminal(el, {
            fontSize: terminalSetting("ui.terminal.font_size"),
            lineHeight: terminalSetting("ui.terminal.line_height"),
            scrollback: terminalSetting("ui.terminal.scrollback"),
            cursorBlink: terminalSetting("ui.terminal.cursor_blink"),
            renderer: terminalSetting("ui.terminal.renderer") === "webgl" ? "webgl" : "dom",
            label: `Terminal in ${name}`,
            onData: (d) => s?.send(d),
            onResize: (c, r) => s?.resize(c, r),
            onSelect: (text) => {
              if (terminalSetting("ui.terminal.copy_on_select")) void navigator.clipboard?.writeText(text).catch(() => {});
            },
          }),
        ]);
        v = t;
        if (!alive) return t.dispose();
        setView(t);
        s = new ShellSession({
          resourceId: id,
          path: path ?? terminalPath(id),
          factory,
          cols: t.cols,
          rows: t.rows,
          sessionId: sessionId ?? remembered(id),
          only: !!sessionId,
          delays: parseDelays(terminalSetting("ui.terminal.reconnect_delays")),
          window: terminalSetting("ui.terminal.reconnect_window"),
          ping: terminalSetting("ui.terminal.ping_interval"),
          onOutput: (b) => t.write(b),
          onTruncated: () => t.write("\r\n\x1b[2m… older output was dropped while you were away …\x1b[0m\r\n"),
          onChange: (x) => {
            if (!alive) return;
            setSnap(x);
            onSnap.current?.(x);
            if (x.phase === "open") remember(id, x.sessionId);
            if (x.phase === "ended" || (x.phase === "connecting" && !x.sessionId)) remember(id, undefined);
            // A dev box, and this session came through the main instance (core/api/lasting.go): it opens after the password.
            if (x.phase === "error" && x.problem?.code === "confirm_password") void confirmHere().then((ok) => ok && alive && s?.resume());
          },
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
      s?.dispose();
      v?.dispose();
      el.remove();
    };
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- one terminal per sandbox
  }, [id]);

  const restart = () => {
    remember(id, undefined);
    view?.clear();
    session?.restart();
    view?.focus();
  };
  const copy = async () => {
    const text = view?.selection();
    if (!text) return toast({ title: "Nothing selected", description: "Drag over the output to select it, or use Select all.", tone: "info" });
    await navigator.clipboard.writeText(text).catch(() => toast({ title: "Couldn't copy", description: "The browser blocked clipboard access. Allow it in the site settings.", tone: "danger" }));
  };
  const openTab = () => {
    if (!popOut) return;
    const live = snap.phase === "open" || snap.phase === "reconnecting" ? snap.sessionId : undefined;
    window.open(terminalPageUrl(popOut.projectId, popOut.envId, id, live), "_blank", "noopener");
  };
  const menu = (): MenuEntry[] => [
    ...(popOut ? [{ kind: "item" as const, label: "Open in a new tab", icon: ExternalLink, onSelect: openTab }, { kind: "separator" as const }] : []),
    { kind: "item", label: "Copy", icon: Copy, disabled: view?.selection() ? false : "Select some output first", onSelect: () => void copy() },
    { kind: "item", label: "Select all", icon: TextSelect, onSelect: () => void view?.selectAll() },
    { kind: "item", label: "Clear", icon: Eraser, onSelect: () => (view?.clear(), view?.focus()) },
    { kind: "separator" },
    { kind: "item", label: "New session", icon: Play, onSelect: restart },
    { kind: "item", label: "End session", icon: Power, danger: true, disabled: snap.phase === "open" ? false : "Not connected", onSelect: () => session?.end() },
  ];
  const onContextMenu = useContextMenu(menu);

  return (
    <div className={cn("k-term relative h-full min-h-0 overflow-hidden bg-bg", !standalone && "rounded-[12px] shadow-[0_0_0_1px_var(--color-line)]")}>
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the terminal's own menu */}
      <div ref={host} className="absolute inset-0" onContextMenu={onContextMenu} data-testid="sandbox-terminal" />
      {/* Anchored right: the button never moves when the shell name springs in to its left. */}
      {!standalone && (
        <div className="absolute top-2 right-2 z-10 flex items-center gap-1">
          <ShellBadge shell={snap.phase === "open" ? snap.shell : undefined} />
          {popOut && (
            <IconButton
              label="Open in a new tab"
              icon={ExternalLink}
              size="icon-sm"
              tipSide="bottom"
              onClick={openTab}
              className="rounded-full bg-surface/85 text-fg-subtle shadow-[0_0_0_1px_var(--color-line)] backdrop-blur-sm hover:text-fg"
            />
          )}
        </div>
      )}
      <Overlay snap={snap} bootError={bootError} onNew={restart} onRetry={() => session?.resume()} />
    </div>
  );
}

/** The shell in use (the image's login shell, or sandbox.shell), top right; it clears out of the way on hover. */
function ShellBadge({ shell }: { shell?: string }) {
  const spring = useSpring("bouncy");
  return (
    <AnimatePresence>
      {shell && (
        <motion.span
          key={shell}
          data-testid="sandbox-shell"
          title={`Running ${shell}. Change it with sandbox.shell (empty: the image's own).`}
          initial={{ opacity: 0, scale: 0.8, y: -4 }}
          animate={{ opacity: 1, scale: 1, y: 0 }}
          exit={{ opacity: 0, scale: 0.9 }}
          whileHover={{ opacity: 0 }}
          transition={spring}
          className="rounded-full bg-surface/85 px-2 py-0.5 font-mono text-[10.5px] text-fg-subtle shadow-[0_0_0_1px_var(--color-line)] backdrop-blur-sm"
        >
          {shell.slice(shell.lastIndexOf("/") + 1)}
        </motion.span>
      )}
    </AnimatePresence>
  );
}

function Overlay({ snap, bootError, onNew, onRetry }: { snap: ShellSnapshot; bootError: string | null; onNew(): void; onRetry(): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  let body: ReactNode = null;
  let key: string = snap.phase;
  if (bootError) {
    key = "boot";
    body = <Card title="The terminal couldn't start" text={`${bootError}. This browser may block WebAssembly (the terminal needs it); allow it or try another browser, then reload.`} />;
  } else if (snap.phase === "connecting") {
    body = (
      <div className="flex items-center gap-2.5 text-[13px] text-fg-muted">
        <SpinnerTrace size={18} className="text-building" />
        {snap.sessionId ? "Resuming your terminal…" : "Opening a terminal…"}
      </div>
    );
  } else if (snap.phase === "reconnecting") {
    body = (
      <div className="flex items-center gap-2.5 rounded-full bg-surface px-3 py-1.5 text-[12px] text-fg-muted shadow-pop">
        <SpinnerAtom size={14} className="text-restarting" />
        Reconnecting…
        <button type="button" className="text-accent hover:underline" onClick={onRetry}>
          Retry now
        </button>
      </div>
    );
  } else if (snap.phase === "ended") {
    body = (
      <Card title={snap.exitCode != null ? `Session ended with exit code ${snap.exitCode}` : "Session ended"} text="The shell exited. Its output stays above until you start a new one.">
        <Button size="sm" variant="primary" icon={Play} onClick={onNew} autoFocus>
          Start new session
        </Button>
      </Card>
    );
  } else if (snap.phase === "error" || snap.phase === "detached") {
    body = (
      <Card title={snap.problem?.title ?? (snap.phase === "detached" ? "Opened in another tab" : "Disconnected")} text={snap.problem?.detail ?? snap.reason ?? "The terminal connection closed."}>
        <Button size="sm" icon={RotateCcw} onClick={snap.phase === "detached" ? onRetry : onNew}>
          {snap.phase === "detached" ? "Take over" : "Try again"}
        </Button>
      </Card>
    );
  }
  return (
    <AnimatePresence>
      {body && (
        <motion.div
          key={key}
          initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.97, y: 4 }}
          animate={{ opacity: 1, scale: 1, y: 0 }}
          exit={{ opacity: 0, scale: 0.98 }}
          transition={spring}
          className={cn("pointer-events-none absolute inset-0 grid place-items-center p-6", snap.phase !== "reconnecting" && "bg-bg/70 backdrop-blur-[2px]", snap.phase === "reconnecting" && "items-start pt-3")}
        >
          <div className="pointer-events-auto">{body}</div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function Card({ title, text, children }: { title: string; text: string; children?: ReactNode }) {
  return (
    <div className="flex max-w-96 flex-col items-center gap-2 rounded-lg bg-surface px-5 py-4 text-center shadow-float">
      <div className="font-display text-[14px] text-fg">{title}</div>
      <div className="text-[12.5px] text-pretty text-fg-muted">{text}</div>
      {children && <div className="mt-1 flex gap-2">{children}</div>}
    </div>
  );
}
