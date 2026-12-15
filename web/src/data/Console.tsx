// The query console. Read-only by default; Write is a deliberate switch that
// confirms every statement (showing it) and flips back to Read-only after each
// write, like TablePlus's Safe mode and DBeaver's Production connection type.
// A dangerous statement (DROP, TRUNCATE, DELETE/UPDATE without WHERE, FLUSHALL…)
// asks for the database's name typed, GitHub's repository-delete pattern.
// ⌘/Ctrl+Enter runs; ↑/↓ in an empty editor walk the history.
import { motion, AnimatePresence } from "motion/react";
import { Eraser, History, Lock, PenLine, Play } from "lucide-react";
import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton, useBusy } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { DropdownMenu } from "@/ui/dropdown";
import { Kbd } from "@/ui/kbd";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Tip } from "@/ui/tooltip";
import { db } from "./api";
import { Grid } from "./Grid";
import { badgeOf, consoleHint, historyStep, type BadgeTone } from "./logic";
import { Problem } from "./parts";
import { clearHistory, loadHistory, remember, usePrefill } from "./store";
import type { Classification, Engine, QueryOutput } from "./types";

type Mode = "read" | "write";

const badgeClass: Record<BadgeTone, string> = {
  idle: "",
  read: "bg-live/14 text-live",
  write: "bg-staged/14 text-staged",
  danger: "bg-danger/16 text-danger",
};

export function Console({ resourceId, engine, dbName }: { resourceId: string; engine: Engine; dbName: string }) {
  const rows = useSetting("ui.data.console_rows");
  const debounce = useSetting("ui.data.classify_debounce");
  const resultH = useSetting("ui.data.result_height");
  const spring = useSpring("bouncy");
  const [text, setText] = useState("");
  const [mode, setMode] = useState<Mode>("read");
  const [cls, setCls] = useState<{ q: string; c: Classification } | null>(null);
  const [out, setOut] = useState<QueryOutput | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [history, setHistory] = useState(() => loadHistory(resourceId));
  const [hist, setHist] = useState(-1);
  const editor = useRef<HTMLTextAreaElement>(null);
  // Busy only while the query runs, not while the confirmation is open (the fill spinner shows after ui.feedback.spinner_delay).
  const running = useBusy();

  // A query sent from elsewhere (Query in console, the palette).
  const prefill = usePrefill(resourceId);
  const seen = useRef(prefill?.n ?? 0);
  useEffect(() => {
    if (!prefill || prefill.n === seen.current) return;
    seen.current = prefill.n;
    setText(prefill.query);
    setHist(-1);
    editor.current?.focus();
  }, [prefill]);

  // Live classification, debounced; a stale answer never overwrites a newer one.
  const q = text.trim();
  useEffect(() => {
    if (!q) return;
    const ac = new AbortController();
    const t = setTimeout(() => {
      db.classify(resourceId, q, ac.signal).then(
        (c) => setCls({ q, c }),
        () => {}, // the badge is a hint; running reports real errors
      );
    }, debounce);
    return () => {
      clearTimeout(t);
      ac.abort();
    };
  }, [q, resourceId, debounce]);
  const badge = badgeOf(q ? cls?.c : null);
  const fresh = cls?.q === q;

  const run = async () => {
    if (running.busy) return;
    if (!q) return editor.current?.focus();
    let confirmText: string | undefined;
    if (mode === "write") {
      const c = fresh ? cls!.c : await db.classify(resourceId, q).catch(() => null);
      const dangerous = !!c?.dangerous;
      const ok = await confirm({
        title: dangerous ? `Run a dangerous statement on ${dbName}?` : `Run this write on ${dbName}?`,
        body: (
          <div className="flex flex-col gap-2">
            <pre className="max-h-48 overflow-auto rounded-sm bg-bg/70 p-2 font-mono text-[11px] leading-[18px] break-all whitespace-pre-wrap text-fg shadow-[inset_0_0_0_1px_var(--color-line)]">{q}</pre>
            <span>
              {c?.reason ?? "Kild can't tell what it changes."} It runs at once (not staged) and is recorded in the activity feed.
              {dangerous && " There's no undo: take a backup first if you might need the data."}
            </span>
          </div>
        ),
        confirmLabel: dangerous ? "Run it" : "Run write",
        danger: dangerous,
        typeToConfirm: dangerous ? dbName : undefined,
      });
      if (!ok) return;
      confirmText = dangerous ? dbName : "yes";
    }
    setHistory(remember(resourceId, q));
    setHist(-1);
    try {
      const p = db.query(resourceId, { query: q, write: mode === "write" || undefined, confirm: confirmText });
      void running.track(p).catch(() => {});
      const res = await p;
      setOut(res);
      setError(null);
    } catch (err) {
      setError(err);
    } finally {
      if (mode === "write") setMode("read"); // back to safe after every write
    }
  };

  const onKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
      e.preventDefault();
      void run();
      return;
    }
    const recalling = !text || (hist >= 0 && text === history[hist]);
    if ((e.key === "ArrowUp" || e.key === "ArrowDown") && recalling && history.length && !e.shiftKey) {
      const next = historyStep(history.length, hist, e.key === "ArrowUp" ? 1 : -1);
      if (next === hist) return;
      e.preventDefault();
      setHist(next);
      setText(next < 0 ? "" : history[next]!);
    }
  };

  const historyMenu: MenuEntry[] = history.length
    ? [
        ...history.slice(0, 20).map(
          (h, i): MenuEntry => ({
            kind: "item",
            label: h.length > 70 ? `${h.slice(0, 70).replace(/\s+/g, " ")}…` : h.replace(/\s+/g, " "),
            onSelect: () => {
              setText(h);
              setHist(i);
              editor.current?.focus();
            },
          }),
        ),
        { kind: "separator" },
        {
          kind: "item",
          label: "Clear history",
          icon: Eraser,
          danger: true,
          onSelect: () => {
            clearHistory(resourceId);
            setHistory([]);
          },
        },
      ]
    : [{ kind: "label", label: "Nothing run yet" }];

  const r = out?.result;
  return (
    <div className="flex flex-col gap-2">
      <div className="flex h-8 items-center gap-2">
        <Segmented<Mode>
          size="sm"
          aria-label="Mode"
          value={mode}
          onChange={setMode}
          items={[
            { value: "read", label: "Read-only", icon: Lock, title: "The database refuses any write" },
            { value: "write", label: "Write", icon: PenLine, title: "Each statement asks before it runs; back to Read-only after each write" },
          ]}
        />
        <span className="flex-1" />
        {/* Reserved slot: the badge springs in without moving anything. */}
        <span className="relative flex h-5 w-[76px] justify-end">
          <AnimatePresence mode="popLayout" initial={false}>
            {badge.tone !== "idle" && (
              <Tip content={badge.reason} key={badge.tone}>
                <motion.span
                  initial={{ opacity: 0, scale: 0.85 }}
                  animate={{ opacity: fresh ? 1 : 0.5, scale: 1 }}
                  exit={{ opacity: 0, scale: 0.9 }}
                  transition={spring}
                  className={cn("inline-flex h-5 items-center rounded-full px-2 font-mono text-[10px] font-medium", badgeClass[badge.tone])}
                >
                  {badge.label}
                </motion.span>
              </Tip>
            )}
          </AnimatePresence>
        </span>
        <DropdownMenu align="end" entries={historyMenu} trigger={<IconButton label="History" icon={History} size="icon-sm" />} />
      </div>

      <div
        className={cn(
          "rounded-sm transition-[box-shadow] duration-[calc(200ms*var(--k-dur,1))] ease-out",
          mode === "write" && "shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-staged)_55%,transparent)]",
        )}
      >
        <textarea
          ref={editor}
          aria-label="Query"
          value={text}
          rows={rows}
          spellCheck={false}
          autoCapitalize="off"
          autoCorrect="off"
          placeholder={consoleHint(engine)}
          onChange={(e) => {
            setText(e.target.value);
            setHist(-1);
          }}
          onKeyDown={onKeyDown}
          className="k-no-ring block w-full resize-y rounded-sm bg-surface-2 px-2.5 py-1.5 font-mono text-xs leading-5 text-fg shadow-[0_0_0_1px_var(--color-line)] outline-none placeholder:text-fg-faint focus-visible:bg-surface-3 focus-visible:shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_70%,transparent),0_0_0_3px_color-mix(in_oklab,var(--color-accent)_22%,transparent)]"
        />
      </div>

      <div className="flex h-7 items-center gap-2">
        <span className={cn("min-w-0 flex-1 truncate text-2xs", badge.tone === "danger" ? "text-danger" : "text-fg-subtle")} title={badge.reason}>
          {badge.tone === "idle"
            ? engine === "mongo"
              ? "One JSON command document per run."
              : engine === "couchdb" || engine === "qdrant"
                ? "One HTTP request per run: METHOD /path, then a JSON body."
                : engine === "redis"
                  ? "One command per run, like redis-cli."
                  : "One statement per run."
            : badge.tone !== "read" && mode === "read"
              ? `${badge.reason} Switch to Write to run it.`
              : badge.reason}
        </span>
        <Button size="sm" variant={mode === "write" ? (badge.tone === "danger" ? "danger" : "primary") : "primary"} icon={Play} onClick={() => void run()} pending={running.spinning} disabled={!q}>
          {mode === "write" ? "Run write" : "Run"}
          <Kbd keys={["mod", "enter"]} className="ml-0.5 [&>span]:bg-scrim/10 [&>span]:text-current/70" />
        </Button>
      </div>

      <div className="flex flex-col gap-1.5" style={{ minHeight: resultH }}>
        {error ? (
          <Problem error={error} key={String((error as Error).message)} />
        ) : r ? (
          <>
            <div className="flex h-5 items-center gap-2 font-mono text-2xs text-fg-subtle tabular">
              {r.command && <span className="text-fg-muted">{r.command}</span>}
              {r.columns.length > 0 && <span>{r.rows.length.toLocaleString()} rows</span>}
              {(r.affected ?? 0) > 0 && <span className="text-staged">{r.affected!.toLocaleString()} affected</span>}
              <span>{r.elapsedMs}ms</span>
              {r.truncated && <span title="db.explorer.max_rows / db.explorer.max_cell_bytes">cut at the server's limit</span>}
            </div>
            {r.columns.length > 0 ? (
              <Grid label="Query result" columns={r.columns} rows={r.rows} className="shrink-0" empty={<p className="sticky left-0 px-3 py-6 font-sans text-xs text-fg-subtle">No rows.</p>} height={resultH} />
            ) : (
              <p className="text-xs text-fg-muted">Done{(r.affected ?? 0) > 0 ? `: ${r.affected} rows changed.` : "."}</p>
            )}
          </>
        ) : (
          <p className="pt-6 text-center text-xs text-fg-faint">Results show here.</p>
        )}
      </div>
    </div>
  );
}
