// Run a command in a sandbox and watch its output stream in (POST
// /v1/sandboxes/{id}/exec/stream): stderr in the danger tone, the exit code
// at the end, Up/Down recall earlier commands, Esc or Stop stops waiting.
import { CornerDownLeft, Square } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { errText } from "@/traces/http";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { SpinnerScan } from "@/ui/spinners";
import { sandboxesApi, type Sandbox } from "./api";
import { can, clip, pushHistory } from "./logic";

type Part = { stream: "stdout" | "stderr" | "cmd"; text: string };
const histKey = (id: string) => `kild.sandbox.history.${id}`;

export function RunView({ s }: { s: Sandbox }) {
  const [cmd, setCmd] = useState("");
  const [parts, setParts] = useState<Part[]>([]);
  const [exit, setExit] = useState<{ code: number; timedOut?: boolean; ms: number } | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [running, setRunning] = useState(false);
  const [hist, setHist] = useState<string[]>(() => {
    try {
      return JSON.parse(localStorage.getItem(histKey(s.id)) ?? "[]") as string[];
    } catch {
      return [];
    }
  });
  const [at, setAt] = useState<number | null>(null);
  const abort = useRef<AbortController | null>(null);
  const out = useRef<HTMLPreElement>(null);
  const maxOut = useSetting("ui.sandboxes.output_bytes");
  const maxHist = useSetting("ui.sandboxes.history");
  const spring = useSpring("snappy");
  const blocked = can(s).exec;

  useEffect(() => () => abort.current?.abort(), []);
  useEffect(() => {
    const el = out.current;
    if (el && el.scrollHeight - el.scrollTop - el.clientHeight < 80) el.scrollTop = el.scrollHeight; // follow the tail unless scrolled up
  }, [parts]);

  const append = (p: Part) =>
    setParts((l) => {
      const last = l[l.length - 1];
      const next = last && last.stream === p.stream ? [...l.slice(0, -1), { ...last, text: last.text + p.text }] : [...l, p];
      let total = next.reduce((n, x) => n + x.text.length, 0);
      while (total > maxOut && next.length > 1) total -= next.shift()!.text.length;
      const first = next[0];
      if (total > maxOut && first) next[0] = { ...first, text: clip(first.text, maxOut) };
      return next;
    });

  const run = async () => {
    const c = cmd.trim();
    if (!c || running || blocked) return;
    const h = pushHistory(hist, c, maxHist);
    setHist(h);
    localStorage.setItem(histKey(s.id), JSON.stringify(h));
    setAt(null);
    setCmd("");
    setExit(null);
    setError(null);
    append({ stream: "cmd", text: `$ ${c}\n` });
    setRunning(true);
    const ctl = new AbortController();
    abort.current = ctl;
    const t0 = performance.now();
    try {
      await sandboxesApi.stream(
        s.id,
        { command: c },
        (ch) => {
          if ("stdout" in ch) append({ stream: "stdout", text: ch.stdout });
          else if ("stderr" in ch) append({ stream: "stderr", text: ch.stderr });
          else setExit({ code: ch.exitCode, timedOut: ch.timedOut, ms: performance.now() - t0 });
        },
        ctl.signal,
      );
    } catch (e) {
      setError(errText(e));
    } finally {
      setRunning(false);
      abort.current = null;
    }
  };

  const recall = (dir: -1 | 1) => {
    if (!hist.length) return;
    const i = at === null ? (dir < 0 ? hist.length - 1 : null) : at + dir;
    if (i === null || i >= hist.length) return (setAt(null), setCmd(""));
    const j = Math.max(0, i);
    setAt(j);
    setCmd(hist[j] ?? "");
  };

  return (
    <div className="flex h-full min-h-0 flex-col gap-2 p-3">
      <div className="relative flex min-h-0 flex-1 flex-col">
      <pre
        ref={out}
        aria-live="polite"
        className="k-term min-h-0 flex-1 overflow-auto rounded-[12px] bg-bg p-3 pb-9 font-mono text-[12.5px] leading-[1.45] whitespace-pre-wrap shadow-[0_0_0_1px_var(--color-line)]"
        data-testid="sandbox-run-output"
      >
        {parts.length === 0 && !running ? (
          <span className="text-fg-subtle">Output shows here as the command runs. Try `uname -a` or `python3 -c 'print(6*7)'`.</span>
        ) : (
          parts.map((p, i) => (
            <span key={i} className={cn(p.stream === "stderr" && "text-danger", p.stream === "cmd" && "text-fg-muted")}>
              {p.text}
            </span>
          ))
        )}
      </pre>
      {/* The result floats in the output's corner: the badge and the error swap in place, nothing moves. */}
      <div className="pointer-events-none absolute right-2 bottom-2 flex max-w-[70%] items-center gap-2 text-[12px] [&>*]:pointer-events-auto">
        <AnimatePresence mode="popLayout" initial={false}>
          {running ? (
            <motion.span key="run" initial={{ opacity: 0, scale: 0.9 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0 }} transition={spring} className="flex items-center gap-1.5 rounded-full bg-surface-3 px-2 leading-5 text-fg-muted">
              <SpinnerScan size={13} /> Running…
            </motion.span>
          ) : exit ? (
            <motion.span
              key={`exit-${exit.code}-${exit.ms}`}
              initial={{ opacity: 0, scale: 0.9 }}
              animate={{ opacity: 1, scale: 1 }}
              exit={{ opacity: 0 }}
              transition={spring}
              className={cn("rounded-full px-2 font-mono leading-5", exit.code === 0 ? "bg-live/15 text-live" : "bg-danger/12 text-danger")}
            >
              {exit.timedOut ? "timed out (124)" : `exit ${exit.code}`} · {Math.round(exit.ms)} ms
            </motion.span>
          ) : error ? (
            <motion.span key="err" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} className="truncate rounded-full bg-surface-3 px-2 leading-5 text-danger shadow-pop" title={error}>
              {error}
            </motion.span>
          ) : null}
        </AnimatePresence>
      </div>
      </div>
      <form
        className="flex items-center gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          void run();
        }}
      >
        <div className="flex h-8 min-w-0 flex-1 items-center gap-2 rounded-md bg-surface px-3 font-mono text-[13px] shadow-[0_0_0_1px_var(--color-line)] focus-within:shadow-[0_0_0_2px_var(--color-accent)]">
          <span className="text-fg-subtle select-none">$</span>
          <input
            aria-label="Command"
            className="min-w-0 flex-1 bg-transparent text-fg outline-none placeholder:text-fg-subtle"
            placeholder={blocked || "A shell command line, run with /bin/sh -c"}
            disabled={!!blocked}
            value={cmd}
            autoComplete="off"
            spellCheck={false}
            onChange={(e) => (setCmd(e.target.value), setAt(null))}
            onKeyDown={(e) => {
              if (e.key === "ArrowUp" || e.key === "ArrowDown") {
                e.preventDefault();
                recall(e.key === "ArrowUp" ? -1 : 1);
              }
              if (e.key === "Escape" && running) abort.current?.abort();
            }}
          />
        </div>
        {running ? (
          <Button size="md" icon={Square} onClick={() => abort.current?.abort()}>
            Stop
          </Button>
        ) : (
          <Button size="md" variant="primary" type="submit" icon={CornerDownLeft} disabled={!cmd.trim() || !!blocked}>
            Run
          </Button>
        )}
      </form>
    </div>
  );
}
