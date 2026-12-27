// A sandbox's terminal filling a browser tab (sandboxTerminalRoute), opened by
// its terminal's Open in a new tab: no app chrome, a slim header with the
// sandbox, its shell and the connection, and the same terminal (it attaches to
// the session handed over in ?session=, so nothing typed is lost). The tab's
// title says which sandbox and shell it is, so several stay tellable apart.
import { Boxes, LayoutDashboard } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import type { ShellPhase, ShellSnapshot } from "@/shell-tab/protocol";
import { IconButton } from "@/ui/button";
import { EmptyState } from "@/ui/empty-state";
import { SpinnerTrace } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { errText } from "@/traces/http";
import { can } from "./logic";
import { useSandboxes, useSandboxesLive } from "./queries";
import { SandboxTerminal } from "./SandboxTerminal";
import { StateMark, Waiting } from "./SandboxesPage";

/** The connection in a word and a tone, for the header. */
const CONN: Record<ShellPhase, { word: string; tone: string }> = {
  connecting: { word: "Connecting", tone: "bg-warning" },
  open: { word: "Connected", tone: "bg-live" },
  reconnecting: { word: "Reconnecting", tone: "bg-warning" },
  ended: { word: "Session ended", tone: "bg-fg-subtle" },
  detached: { word: "Open in another tab", tone: "bg-fg-subtle" },
  error: { word: "Disconnected", tone: "bg-danger" },
  closed: { word: "Closed", tone: "bg-fg-subtle" },
};

const shellName = (sh?: string) => (sh ? sh.slice(sh.lastIndexOf("/") + 1) : undefined);

export function SandboxTerminalPage({ projectId, envId, id, session }: { projectId: string; envId: string; id: string; session?: string }) {
  useSandboxesLive(envId);
  const list = useSandboxes(envId);
  const s = list.data?.find((x) => x.id === id);
  const [snap, setSnap] = useState<ShellSnapshot>();

  const dashboard = `/p/${encodeURIComponent(projectId)}/e/${encodeURIComponent(envId)}/sandboxes?sb=${encodeURIComponent(id)}&pane=terminal`;
  return (
    <TerminalFrame mark={s ? <StateMark s={s} /> : <span className="size-3.5" />} name={s?.name ?? "Sandbox"} snap={snap} dashboard={dashboard}>
      {list.error ? (
        <EmptyState icon={Boxes} title="Couldn't load the sandbox" body={errText(list.error)} />
      ) : !list.data ? (
        <div className="grid h-full place-items-center">
          <SpinnerTrace size={20} className="text-building" />
        </div>
      ) : !s ? (
        <EmptyState icon={Boxes} title="This sandbox is gone" body="It was deleted, maybe by its timeout, or it isn't in this environment. Open the dashboard to start another one." />
      ) : can(s).exec ? (
        <Waiting s={s} />
      ) : (
        <SandboxTerminal id={s.id} name={s.name} sessionId={session} standalone onSnapshot={setSnap} />
      )}
    </TerminalFrame>
  );
}

/** A tab that is one terminal: the slim header over it, for sandboxes and for services (termshare/ServiceTerminalPage.tsx). */
export function TerminalFrame({ mark, name, snap, dashboard, children }: { mark: ReactNode; name: string; snap?: ShellSnapshot; dashboard: string; children: ReactNode }) {
  const bouncy = useSpring("bouncy");
  const shell = shellName(snap?.phase === "open" ? snap.shell : undefined);
  const conn = snap ? CONN[snap.phase] : undefined;

  useEffect(() => {
    const was = document.title;
    document.title = [name, shell, "Terminal", "Kild"].filter(Boolean).join(" · ");
    return () => void (document.title = was);
  }, [name, shell]);

  return (
    <div className="flex h-dvh flex-col bg-bg">
      <header className="flex h-9 shrink-0 items-center gap-2 border-b border-line/60 pr-1.5 pl-3 text-xs">
        {mark}
        <h1 className="min-w-0 truncate font-display text-[13px] font-semibold text-fg">{name}</h1>
        {/* Fixed slots: the shell and the connection spring in without moving the name. */}
        <AnimatePresence initial={false} mode="popLayout">
          {shell && (
            <motion.span key={shell} initial={{ opacity: 0, scale: 0.8 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.9 }} transition={bouncy} className="rounded-full bg-surface-2 px-2 py-0.5 font-mono text-[10.5px] text-fg-subtle shadow-[0_0_0_1px_var(--color-line)]">
              {shell}
            </motion.span>
          )}
        </AnimatePresence>
        <span className="flex-1" />
        {conn && (
          <Tip content={snap?.reason ?? snap?.problem?.detail ?? conn.word}>
            <span className="flex items-center gap-1.5 text-2xs text-fg-subtle" aria-live="polite">
              <span className={cn("size-1.5 rounded-full transition-colors duration-[calc(300ms*var(--k-dur,1))]", conn.tone)} />
              {conn.word}
            </span>
          </Tip>
        )}
        <IconButton label="Open in the dashboard" icon={LayoutDashboard} size="icon-sm" tipSide="bottom" onClick={() => void window.open(dashboard, "_blank", "noopener")} />
      </header>
      <main className="relative min-h-0 flex-1">{children}</main>
    </div>
  );
}
