// The Shell tab (D45, docs/18-ui-design.md "Service panel"): a web terminal
// into the running container. One terminal per service panel; the session
// survives tab switches and dropped sockets (it resumes with the bytes
// received so far) for terminal.reconnect_grace.
//
// Layout never shifts: the toolbar keeps its height, the status pill sits on
// the left with the controls pinned right, and every state (connecting,
// reconnecting, ended, detached, error, find) is an overlay on the terminal.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowDown, ArrowUp, Clipboard, ClipboardPaste, Copy, Eraser, KeyRound, MoreHorizontal, Play, Plug, Power, RotateCcw, Search, SquareTerminal, TextSelect, UserRoundPlus, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type KeyboardEvent as ReactKeyboardEvent, type ReactNode } from "react";
import type { Resource } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { isMac } from "@/ui/kbd";
import type { MenuEntry } from "@/ui/menu-types";
import { Select } from "@/ui/select";
import { SpinnerAtom, SpinnerTrace } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { shellApi, type Replicas } from "./api";
import { parseDelays, terminalSetting, useTerminalSetting } from "./config";
import { ShellSession, type ShellSnapshot } from "./protocol";
import { SshDialog } from "./SshDialog";
import { cliShell } from "./ssh";
import { copyText } from "@/panel/CopyButton";
import { replicaPlace } from "@/nodes/placement-logic";
import { usePlaces } from "@/nodes/placement-queries";
import { openTerminal, takeKeyboard, type TerminalView } from "./terminal";
import { useTermShares } from "@/termshare/api";
import { openTermShare } from "@/termshare/store";

/** Shortcuts: browser-terminal conventions (GNOME Terminal / Windows Terminal on Linux and Windows, Terminal.app on macOS). */
export const shellKeys = {
  copy: isMac ? ["mod", "c"] : ["ctrl", "shift", "c"],
  paste: isMac ? ["mod", "v"] : ["ctrl", "shift", "v"],
  selectAll: isMac ? ["mod", "a"] : ["ctrl", "shift", "a"],
  find: isMac ? ["mod", "f"] : ["ctrl", "shift", "f"],
  clear: isMac ? ["mod", "k"] : ["ctrl", "shift", "k"],
};

/** Session ids by resource, so coming back to the tab (or reloading) resumes the same shell. */
const KEY = "kild.shell.sessions";
function remembered(rid: string): string | undefined {
  try {
    return (JSON.parse(sessionStorage.getItem(KEY) ?? "{}") as Record<string, string>)[rid];
  } catch {
    return undefined;
  }
}
function remember(rid: string, id: string | undefined) {
  try {
    const m = JSON.parse(sessionStorage.getItem(KEY) ?? "{}") as Record<string, string>;
    if (id) m[rid] = id;
    else delete m[rid];
    sessionStorage.setItem(KEY, JSON.stringify(m));
  } catch {
    // storage off: sessions just don't resume after a reload
  }
}

export const replicasKey = (rid: string, dep?: string, state?: string) => ["shell", "replicas", rid, dep ?? "", state ?? ""] as const;

export function ShellTab({ envId, resource: r }: { envId: string; resource: Resource }) {
  const q = useQuery({ queryKey: replicasKey(r.id, r.status?.deploymentId, r.status?.state), queryFn: () => shellApi.replicas(r.id), enabled: !!r.status });
  const [replica, setReplica] = useState<number | undefined>(undefined);
  const [ssh, setSsh] = useState(false);

  const reason = !r.status
    ? "Deploy it first: the shell opens inside the running container."
    : q.data && !q.data.shell
      ? (q.data.shellReason ?? "Shells aren't available for this service.")
      : q.data && !q.data.replicas.length
        ? r.status.state === "sleeping"
          ? "It is sleeping. Start it (right-click the node → Start) and the shell opens."
          : r.status.state === "paused"
            ? "It is paused. Resume it (right-click the node → Resume) and the shell opens."
            : "No replica is running right now. Check its deployment and runtime logs, then come back."
        : undefined;

  return (
    <div className="flex h-full flex-col gap-2" data-testid="shell-tab">
      {reason ? (
        <Unavailable reason={reason} onSsh={() => setSsh(true)} />
      ) : q.isError ? (
        <Unavailable reason={(q.error as Error).message} detail={(q.error as { detail?: string }).detail} onRetry={() => void q.refetch()} onSsh={() => setSsh(true)} />
      ) : !q.data ? (
        <Shell skeleton />
      ) : (
        <Console key={r.id} envId={envId} r={r} replicas={q.data} replica={replica} onReplica={setReplica} onSsh={() => setSsh(true)} />
      )}
      <SshDialog open={ssh} onOpenChange={setSsh} resourceId={r.id} onShare={shareBlocked(r) ? undefined : () => (setSsh(false), shareTerminal(envId, r))} />
    </div>
  );
}

/** Why a guest can't be let into this resource's terminal; false when one can. */
const shareBlocked = (r: Resource) => (r.kind === "vm" ? "A machine has one console, which everybody in it shares, so it can't be given to a guest" : false);
const shareTerminal = (envId: string, r: Resource) => openTermShare({ envId, resourceId: r.id, name: r.name });

/** Opens Share terminal; a small green mark while guests are in there. */
function ShareButton({ envId, resource: r }: { envId: string; resource: Resource }) {
  const blocked = shareBlocked(r);
  const guests = (useTermShares(envId, !blocked).data?.sessions ?? []).filter((g) => g.resourceId === r.id && !g.endedAt).length;
  const spring = useSpring("bouncy");
  return (
    <span className="relative">
      <IconButton label={blocked || (guests ? `Share terminal: ${guests} ${guests === 1 ? "guest is" : "guests are"} in there` : "Share terminal")} icon={UserRoundPlus} size="icon-sm" disabled={!!blocked} onClick={() => shareTerminal(envId, r)} />
      <AnimatePresence>
        {guests > 0 && <motion.span key="g" aria-hidden initial={{ scale: 0 }} animate={{ scale: 1 }} exit={{ scale: 0 }} transition={spring} className="pointer-events-none absolute top-0.5 right-0.5 size-1.5 rounded-full bg-live shadow-[0_0_0_2px_var(--color-surface)]" />}
      </AnimatePresence>
    </span>
  );
}

function Shell({ skeleton, toolbar, children }: { skeleton?: boolean; toolbar?: ReactNode; children?: ReactNode }) {
  return (
    <>
      <div className="@container flex h-8 shrink-0 items-center gap-2">{toolbar ?? (skeleton && <div className="h-6 w-28 rounded-full bg-surface" />)}</div>
      <div className="k-term relative min-h-0 flex-1 overflow-hidden rounded-[12px] bg-bg shadow-[0_0_0_1px_var(--color-line)]">{children}</div>
    </>
  );
}

function Unavailable({ reason, detail, onRetry, onSsh }: { reason: string; detail?: string; onRetry?: () => void; onSsh: () => void }) {
  return (
    <Shell toolbar={<Pill tone="old" label="Unavailable" />}>
      <div className="absolute inset-0 grid place-items-center p-6">
        {/* The reason is a title ("x is not running"): end it before the detail. */}
        <Card icon={SquareTerminal} title="No shell right now" body={detail ? `${reason.replace(/[^.!?]$/, "$&.")} ${detail}` : reason} testId="shell-unavailable">
          {onRetry && (
            <Button size="sm" icon={RotateCcw} onClick={onRetry}>
              Try again
            </Button>
          )}
          <Button size="sm" variant="ghost" icon={KeyRound} onClick={onSsh}>
            SSH access
          </Button>
        </Card>
      </div>
    </Shell>
  );
}

// ---------------------------------------------------------------- the live console

function Console({ envId, r, replicas, replica, onReplica, onSsh }: { envId: string; r: Resource; replicas: Replicas; replica?: number; onReplica(n: number): void; onSsh(): void }) {
  const host = useRef<HTMLDivElement>(null);
  const [t, setView] = useState<TerminalView | null>(null);
  const [s, setSession] = useState<ShellSession | null>(null);
  const [snap, setSnap] = useState<ShellSnapshot>({ phase: "connecting", resumed: false, attempt: 0 });
  const [hasOutput, setHasOutput] = useState(false);
  const [bootError, setBootError] = useState<string | null>(null);
  const [find, setFind] = useState(false);
  const qc = useQueryClient();
  const places = usePlaces(envId, r.id).replicas;

  useEffect(() => {
    if (!host.current) return;
    // Its own element per mount: a StrictMode remount must not share one with a terminal still initialising.
    const el = document.createElement("div");
    el.className = "absolute inset-0";
    host.current.append(el);
    let alive = true;
    let session: ShellSession | null = null;
    let view: TerminalView | null = null;
    void (async () => {
      try {
        const [factory, v] = await Promise.all([
          shellApi.socket(),
          openTerminal(el, {
            fontSize: terminalSetting("ui.terminal.font_size"),
            lineHeight: terminalSetting("ui.terminal.line_height"),
            scrollback: terminalSetting("ui.terminal.scrollback"),
            cursorBlink: terminalSetting("ui.terminal.cursor_blink"),
            renderer: terminalSetting("ui.terminal.renderer") === "webgl" ? "webgl" : "dom",
            label: `Shell in ${r.name}`,
            onData: (d) => session?.send(d),
            onResize: (c, rw) => session?.resize(c, rw),
            onSelect: (text) => {
              if (terminalSetting("ui.terminal.copy_on_select")) void navigator.clipboard?.writeText(text).catch(() => {});
            },
          }),
        ]);
        view = v;
        if (!alive) return v.dispose();
        setView(v);
        session = new ShellSession({
          resourceId: r.id,
          factory,
          cols: v.cols,
          rows: v.rows,
          replica,
          sessionId: remembered(r.id),
          delays: parseDelays(terminalSetting("ui.terminal.reconnect_delays")),
          window: terminalSetting("ui.terminal.reconnect_window"),
          ping: terminalSetting("ui.terminal.ping_interval"),
          onOutput: (b) => {
            v.write(b);
            setHasOutput(true);
          },
          onTruncated: () => v.write("\r\n\x1b[2m… older output was dropped while you were away …\x1b[0m\r\n"),
          onChange: (x) => {
            if (!alive) return;
            setSnap(x);
            if (x.phase === "open") remember(r.id, x.sessionId);
            if (x.phase === "ended" || (x.phase === "connecting" && !x.sessionId)) remember(r.id, undefined);
            if (x.phase === "ended" || x.phase === "open") void qc.invalidateQueries({ queryKey: ["shell", "sessions"] });
          },
        });
        setSession(session);
        session.connect();
        takeKeyboard(el, v);
      } catch (e) {
        if (alive) setBootError(e instanceof Error ? e.message : String(e));
      }
    })();
    return () => {
      alive = false;
      session?.dispose(); // the shell keeps running for terminal.reconnect_grace: coming back resumes it
      view?.dispose();
      el.remove();
    };
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- one terminal per resource; replica changes go through restart(), not a remount
  }, [r.id]);

  const open = snap.phase === "open";

  const copy = async () => {
    const text = t?.selection();
    if (!text) return toast({ title: "Nothing selected", description: "Drag over the output to select it, or use Select all.", tone: "info" });
    try {
      await navigator.clipboard.writeText(text);
    } catch {
      toast({ title: "Couldn't copy", description: "The browser blocked clipboard access. Allow it for this site in the address bar's site settings, or use your browser's Copy.", tone: "danger" });
    }
  };
  const paste = async () => {
    try {
      const text = await navigator.clipboard.readText();
      if (text) s?.send(text);
      t?.focus();
    } catch {
      toast({ title: "Couldn't paste", description: `The browser blocked reading the clipboard. Allow it in the site settings, or press ${isMac ? "⌘V" : "Ctrl+V"} inside the terminal.`, tone: "danger" });
    }
  };
  const clear = () => {
    t?.clear();
    if (open) s?.send("\x0c"); // Ctrl+L: the shell redraws its prompt
    t?.focus();
  };
  const newSession = (rep = replica) => {
    const old = snap.phase === "open" ? snap.sessionId : undefined;
    if (old) void shellApi.endSession(old).catch(() => {});
    remember(r.id, undefined);
    t?.clear();
    setHasOutput(false);
    s?.restart(rep);
    t?.focus();
  };
  const end = async () => {
    const ok = await confirm({ title: "End this shell?", body: "Anything still running in it is stopped (SIGHUP).", confirmLabel: "End session", danger: true });
    if (ok) s?.end();
  };
  const copySsh = async () => {
    try {
      const info = await shellApi.ssh(r.id);
      if (!info.command) throw new Error(info.error ?? "The SSH gateway is off.");
      await navigator.clipboard.writeText(info.command);
      toast({ title: "SSH command copied", description: info.command, tone: "success" });
    } catch (e) {
      toast({ title: "Couldn't copy the SSH command", description: e instanceof Error ? e.message : String(e), tone: "danger", action: { label: "SSH access", onClick: onSsh } });
    }
  };
  const pickReplica = (n: number) => {
    onReplica(n);
    newSession(n);
  };

  const menu = (): MenuEntry[] => [
    { kind: "item", label: "Copy", icon: Copy, shortcut: shellKeys.copy, disabled: t?.selection() ? false : "Select some output first", onSelect: () => void copy() },
    { kind: "item", label: "Paste", icon: ClipboardPaste, shortcut: shellKeys.paste, disabled: open ? false : "Not connected", onSelect: () => void paste() },
    { kind: "item", label: "Select all", icon: TextSelect, shortcut: shellKeys.selectAll, onSelect: () => void t?.selectAll() },
    { kind: "item", label: "Find…", icon: Search, shortcut: shellKeys.find, onSelect: () => setFind(true) },
    { kind: "item", label: "Clear", icon: Eraser, shortcut: shellKeys.clear, onSelect: clear },
    { kind: "separator" },
    { kind: "item", label: "New session", icon: Play, onSelect: () => newSession() },
    { kind: "item", label: "End session", icon: Power, danger: true, disabled: open ? false : "Not connected", onSelect: () => void end() },
    { kind: "separator" },
    { kind: "item", label: "Copy CLI command", icon: SquareTerminal, onSelect: () => void copyText(cliShell(r.id), "the CLI command") },
    { kind: "item", label: "Copy SSH command", icon: Clipboard, onSelect: () => void copySsh() },
    { kind: "item", label: "SSH access…", icon: KeyRound, onSelect: onSsh },
    { kind: "item", label: "Share terminal…", icon: UserRoundPlus, disabled: shareBlocked(r), onSelect: () => shareTerminal(envId, r) },
  ];
  const onContextMenu = useContextMenu(menu);

  const onKeyDownCapture = (e: ReactKeyboardEvent) => {
    const mod = isMac ? e.metaKey : e.ctrlKey && e.shiftKey;
    if (!mod || e.altKey) return;
    const k = e.key.toLowerCase();
    const run = (f: () => void) => {
      e.preventDefault();
      e.stopPropagation();
      f();
    };
    if (k === "f") return run(() => setFind(true));
    if (k === "k") return run(clear);
    if (!isMac && k === "c") return run(() => void copy());
    if (!isMac && k === "v") return run(() => void paste());
  };

  const multi = replicas.replicas.length > 1;
  const on = (index: number) => {
    const p = places.find((x) => x.replica === index);
    return p && replicaPlace(p);
  };
  const toolbar = (
    <>
      <StatusPill snap={snap} multi={multi} onReconnect={() => s?.resume()} />
      {multi && (
        <div className="h-7 shrink-0 rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
          <Select<string>
            variant="bare"
            aria-label="Replica"
            className="min-w-22 text-[12px]"
            value={String(snap.replica ?? replica ?? 0)}
            onChange={(v) => pickReplica(Number(v))}
            items={replicas.replicas.map((x) => ({ value: String(x.index), label: `Replica ${x.index}`, hint: [on(x.index), x.healthy ? undefined : "unhealthy"].filter(Boolean).join(", ") || undefined }))}
          />
        </div>
      )}
      <div className="flex shrink-0 items-center gap-0.5">
        {/* Too narrow for all: Find steps aside, it is in the menus and on its shortcut. */}
        <span className={cn("flex", multi && "@max-[480px]:hidden")}>
          <IconButton label="Find" shortcut={shellKeys.find} icon={Search} size="icon-sm" onClick={() => setFind((f) => !f)} />
        </span>
        <IconButton label="SSH access" icon={KeyRound} size="icon-sm" onClick={onSsh} />
        <ShareButton envId={envId} resource={r} />
        <Sessions currentId={snap.sessionId} />
        <DropdownMenu align="end" trigger={<IconButton label="More" icon={MoreHorizontal} size="icon-sm" />} entries={menu()} />
      </div>
    </>
  );

  return (
    <Shell toolbar={toolbar}>
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- terminal shortcuts are caught before the shell sees them */}
      <div className="absolute inset-0" onContextMenu={onContextMenu} onKeyDownCapture={onKeyDownCapture}>
        <div ref={host} className="absolute inset-0" data-testid="shell-terminal" />
      </div>
      <FindBar open={find} term={t} onClose={() => (setFind(false), t?.focus())} />
      <Overlays
        snap={snap}
        hasOutput={hasOutput}
        bootError={bootError}
        onNew={() => newSession()}
        onResume={() => s?.resume()}
        onSsh={onSsh}
      />
    </Shell>
  );
}

// ---------------------------------------------------------------- status

const toneDot = { live: "bg-live", building: "bg-building", restarting: "bg-restarting", crashed: "bg-crashed", old: "bg-old" } as const;
type Tone = keyof typeof toneDot;
const toneText: Record<Tone, string> = { live: "text-live", building: "text-building", restarting: "text-restarting", crashed: "text-crashed", old: "text-old" };

function Pill({ tone, label, spinner, children }: { tone: Tone; label: string; spinner?: ReactNode; children?: ReactNode }) {
  const spring = useSpring("bouncy");
  return (
    <output aria-live="polite" data-testid="shell-status" className="mr-auto flex h-7 min-w-0 items-center gap-1.5 rounded-full bg-surface px-2.5 text-[12px] text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
      <span className="grid size-3.5 shrink-0 place-items-center">
        <AnimatePresence mode="popLayout" initial={false}>
          <motion.span key={spinner ? "spin" : tone} initial={{ scale: 0.5, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: 0.5, opacity: 0 }} transition={spring} className="grid place-items-center">
            {spinner ?? <span className={cn("size-2 rounded-full", toneDot[tone], tone === "live" && "shadow-[0_0_8px_var(--color-live)]")} />}
          </motion.span>
        </AnimatePresence>
      </span>
      <span title={label} className="truncate text-fg">{label}</span>
      {children}
    </output>
  );
}

// The shell and replica step aside when the panel is too narrow for them and the buttons (the replica picker says one of them anyway).
function StatusPill({ snap, multi, onReconnect }: { snap: ShellSnapshot; multi: boolean; onReconnect(): void }) {
  switch (snap.phase) {
    case "connecting":
      return <Pill tone="building" label={snap.sessionId ? "Resuming…" : "Starting a shell…"} spinner={<SpinnerTrace size={14} className="text-building" />} />;
    case "open":
      return (
        <Pill tone="live" label="Connected">
          <span className={cn("hidden font-mono text-[11px] whitespace-nowrap text-fg-subtle", multi ? "@min-[600px]:inline" : "@min-[460px]:inline")}>
            {snap.shell}
            {snap.replica !== undefined && ` · replica ${snap.replica}`}
          </span>
        </Pill>
      );
    case "reconnecting":
      return (
        <Pill tone="restarting" label="Reconnecting…" spinner={<SpinnerAtom size={14} className="text-restarting" />}>
          <button type="button" onClick={onReconnect} className="shrink-0 text-[11px] whitespace-nowrap text-accent hover:underline">
            Retry now
          </button>
        </Pill>
      );
    case "ended":
      return <Pill tone="old" label={snap.exitCode != null ? `Ended · exit ${snap.exitCode}` : "Ended"} />;
    case "detached":
      return <Pill tone="restarting" label="Open in another tab" />;
    case "error":
      return <Pill tone="crashed" label="Disconnected" />;
    default:
      return <Pill tone="old" label="Closed" />;
  }
}

// ---------------------------------------------------------------- overlays

function Overlays({ snap, hasOutput, bootError, onNew, onResume, onSsh }: { snap: ShellSnapshot; hasOutput: boolean; bootError: string | null; onNew(): void; onResume(): void; onSsh(): void }) {
  let card: ReactNode = null;
  let key = snap.phase as string;
  if (bootError) {
    key = "boot";
    card = (
      <Card icon={X} tone="crashed" title="The terminal couldn't start" body={`${bootError}. This browser may block WebAssembly (needed by the terminal); try another browser or allow it, then reload.`} testId="shell-error">
        <Button size="sm" onClick={() => location.reload()}>
          Reload
        </Button>
      </Card>
    );
  } else if (snap.phase === "connecting" && !hasOutput) {
    card = (
      <div className="flex items-center gap-2.5 text-[13px] text-fg-muted">
        <SpinnerTrace size={18} className="text-building" />
        {snap.sessionId ? "Resuming your shell…" : "Starting a shell…"}
      </div>
    );
  } else if (snap.phase === "ended") {
    card = (
      <Card icon={Power} title={snap.exitCode != null ? `Session ended with exit code ${snap.exitCode}` : "Session ended"} body={snap.reason && snap.reason !== "exited" && snap.reason !== "closed" ? snap.reason : "The shell exited. Its output stays above until you start a new one."} testId="shell-ended">
        <Button size="sm" variant="primary" icon={Play} onClick={onNew} autoFocus>
          Start new session
        </Button>
      </Card>
    );
  } else if (snap.phase === "detached") {
    card = (
      <Card icon={Plug} tone="restarting" title="Opened in another tab" body={snap.reason ?? "This shell was taken over by another tab or window. Take it back here; the other one is disconnected."} testId="shell-detached">
        <Button size="sm" variant="primary" onClick={onResume} autoFocus>
          Take over
        </Button>
        <Button size="sm" variant="ghost" onClick={onNew}>
          New session
        </Button>
      </Card>
    );
  } else if (snap.phase === "error" && snap.problem) {
    const p = snap.problem;
    card = (
      <Card icon={X} tone="crashed" title={p.title} body={p.detail} testId="shell-error">
        {p.code === "reconnect_timeout" ? (
          <Button size="sm" variant="primary" icon={RotateCcw} onClick={onResume} autoFocus>
            Reconnect
          </Button>
        ) : (
          <Button size="sm" variant="primary" icon={RotateCcw} onClick={onNew} autoFocus>
            Try again
          </Button>
        )}
        {(p.code === "shell_disabled" || p.code === "no_shell") && (
          <Button size="sm" variant="ghost" icon={KeyRound} onClick={onSsh}>
            SSH access
          </Button>
        )}
      </Card>
    );
  }
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const dim = !!card && snap.phase !== "connecting";
  return (
    <>
      <AnimatePresence>
        {dim && <motion.div key="dim" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} className="pointer-events-none absolute inset-0 bg-bg/55 backdrop-blur-[1.5px]" />}
      </AnimatePresence>
      <AnimatePresence mode="wait">
        {card && (
          <motion.div
            key={key}
            initial={{ opacity: 0, scale: reduce ? 1 : 0.96, y: reduce ? 0 : 6 }}
            animate={{ opacity: 1, scale: 1, y: 0, transition: { ...spring, delay: snap.phase === "connecting" ? 0.15 : 0 } }}
            exit={{ opacity: 0, scale: reduce ? 1 : 0.98, transition: { duration: 0.12 } }}
            className="pointer-events-none absolute inset-0 grid place-items-center p-6"
          >
            <div className="pointer-events-auto grid min-w-0 justify-items-center">{card}</div>
          </motion.div>
        )}
      </AnimatePresence>
    </>
  );
}

function Card({ icon: Icon, tone, title, body, children, testId }: { icon: typeof X; tone?: Tone; title: string; body?: string; children?: ReactNode; testId?: string }) {
  return (
    <div data-testid={testId} role="alert" className="flex w-[min(380px,100%)] flex-col items-center gap-3 rounded-[14px] bg-overlay p-5 text-center shadow-[0_0_0_1px_var(--color-line),0_16px_48px_color-mix(in_oklab,var(--color-shadow)_45%,transparent)] backdrop-blur">
      <span className={cn("grid size-9 place-items-center rounded-full bg-tint/[0.06]", tone ? toneText[tone] : "text-fg-muted")}>
        <Icon size={18} strokeWidth={1.9} />
      </span>
      <div className="flex flex-col gap-1">
        <div className="font-medium text-pretty text-fg">{title}</div>
        {body && <div className="text-[13px] text-pretty text-fg-muted">{body}</div>}
      </div>
      {children && <div className="flex flex-wrap justify-center gap-2">{children}</div>}
    </div>
  );
}

// ---------------------------------------------------------------- find

function FindBar({ open, term, onClose }: { open: boolean; term: TerminalView | null; onClose(): void }) {
  const [q, setQ] = useState("");
  const [cs, setCs] = useState(false);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const input = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (open) input.current?.select();
    else term?.clearSearch();
  }, [open, term]);
  const search = (v: string, c = cs) => {
    setQ(v);
    term?.search(v, c);
  };
  return (
    <AnimatePresence>
      {open && (
        <motion.div
          initial={{ opacity: 0, y: reduce ? 0 : -8, scale: reduce ? 1 : 0.97 }}
          animate={{ opacity: 1, y: 0, scale: 1 }}
          exit={{ opacity: 0, y: reduce ? 0 : -6, scale: reduce ? 1 : 0.98, transition: { duration: 0.12 } }}
          transition={spring}
          style={{ transformOrigin: "top right" }}
          className="absolute top-2 right-3 z-10 flex h-8 items-center gap-0.5 rounded-[10px] bg-overlay pr-1 pl-2.5 shadow-[0_0_0_1px_var(--color-line-strong),0_8px_24px_color-mix(in_oklab,var(--color-shadow)_40%,transparent)] backdrop-blur"
        >
          <Search size={13} className="shrink-0 text-fg-subtle" aria-hidden />
          <input
            ref={input}
            aria-label="Find in terminal"
            value={q}
            onChange={(e) => search(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                e.preventDefault();
                if (e.shiftKey) term?.findPrevious();
                else term?.findNext();
              }
              if (e.key === "Escape") {
                e.preventDefault();
                e.stopPropagation();
                onClose();
              }
            }}
            placeholder="Find"
            spellCheck={false}
            className="w-36 bg-transparent px-1.5 text-[13px] text-fg outline-none placeholder:text-fg-subtle"
          />
          <button
            type="button"
            aria-pressed={cs}
            title="Match case"
            onClick={() => (setCs(!cs), search(q, !cs))}
            className={cn("h-6 rounded-md px-1.5 font-mono text-[11px] transition-colors", cs ? "bg-accent/20 text-accent" : "text-fg-subtle hover:text-fg")}
          >
            Aa
          </button>
          <IconButton label="Previous match" shortcut={["shift", "enter"]} icon={ArrowUp} size="icon-sm" onClick={() => term?.findPrevious()} />
          <IconButton label="Next match" shortcut={["enter"]} icon={ArrowDown} size="icon-sm" onClick={() => term?.findNext()} />
          <IconButton label="Close find" shortcut={["esc"]} icon={X} size="icon-sm" onClick={onClose} />
        </motion.div>
      )}
    </AnimatePresence>
  );
}

// ---------------------------------------------------------------- my open sessions

function Sessions({ currentId }: { currentId?: string }) {
  const refresh = useTerminalSetting("ui.terminal.sessions_refresh");
  const qc = useQueryClient();
  const { data = [], dataUpdatedAt } = useQuery({ queryKey: ["shell", "sessions"], queryFn: () => shellApi.sessions(), refetchInterval: refresh || false });
  const since = (ms: number) => {
    const m = Math.max(0, Math.round((dataUpdatedAt - ms) / 60000));
    return m < 60 ? `${m}m` : `${Math.floor(m / 60)}h ${m % 60}m`;
  };
  const endOne = async (id: string, name: string) => {
    const ok = await confirm({ title: `End the shell in ${name}?`, body: "Anything still running in it is stopped.", confirmLabel: "End session", danger: true });
    if (!ok) return;
    try {
      await shellApi.endSession(id);
    } catch (e) {
      toast({ title: "Couldn't end the session", description: e instanceof Error ? e.message : String(e), tone: "danger" });
    }
    void qc.invalidateQueries({ queryKey: ["shell", "sessions"] });
  };
  const entries: MenuEntry[] = data.length
    ? [
        { kind: "label", label: "Your open shells · click to end" },
        ...data.map(
          (x): MenuEntry => ({
            kind: "item",
            label: `${x.resourceName} · replica ${x.replica} · ${x.source} · ${since(x.startedMs)}${x.id === currentId ? " (this one)" : ""}`,
            icon: Power,
            danger: true,
            onSelect: () => void endOne(x.id, x.resourceName),
          }),
        ),
      ]
    : [{ kind: "label", label: "No open shells" }];
  return (
    <DropdownMenu
      align="end"
      entries={entries}
      trigger={
        <button
          type="button"
          aria-label={`Your open shells: ${data.length}`}
          className="inline-flex h-7 min-w-7 items-center justify-center rounded-md px-1.5 font-mono text-[11px] text-fg-muted tabular-nums transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.05] active:scale-[0.94]"
        >
          <SquareTerminal size={14} className="mr-1" aria-hidden />
          {data.length}
        </button>
      }
    />
  );
}
