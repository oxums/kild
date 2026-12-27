// The spark button's prompt (D166): a small field under the query bar where
// you type what you want ("p95 by service", "make it a heatmap"). The model
// gets the query in the bar as context and answers once with a checked query,
// which goes straight into the bar. No chat opens and nothing is saved.
// While it works: the stencil spinner beside a shimmering "Thinking"
// (CLAUDE.md). With no model provider, or the assistant off, the prompt says
// so and where to turn it on.
import { useQuery } from "@tanstack/react-query";
import { ArrowUp, Plus, Settings2, Sparkles, Square } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState } from "react";
import { ApiError } from "@/api/api";
import { assistantApi } from "@/assistant/api";
import { qks } from "@/assistant/store";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { requestAddProvider } from "@/settings/ai/add-request";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { Kbd } from "@/ui/kbd";
import { Spinner } from "@/ui/spinners";
import { queryApi, type QueryAnswer } from "./api";

const openAiSettings = (add: boolean) => {
  if (add) requestAddProvider();
  // loaded when asked for: the router imports every page, this file among them
  void import("@/app/router").then(({ router }) => router.navigate({ to: "/settings", search: { section: "AI" } }));
};

export function SparkPrompt({
  projectId,
  envId,
  query,
  viz,
  onDone,
  onClose,
}: {
  projectId: string;
  envId?: string;
  /** The query now in the bar: the model's context. */
  query: string;
  viz?: string;
  /** A checked query came back. */
  onDone(a: QueryAnswer): void;
  onClose(): void;
}) {
  const spring = useSpring("snappy");
  const bouncy = useSpring("bouncy");
  const speed = useSetting("ui.motion.speed");
  const hints = useSetting("ui.query.ai_suggestions");
  const status = useQuery({ queryKey: qks.status(envId, projectId), queryFn: () => assistantApi.status({ environmentId: envId, projectId }), staleTime: 30_000 });
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  // what came back instead of a query: the model's reason, or a failure
  const [note, setNote] = useState<{ tone: "info" | "error"; text: string; code?: string }>();
  const abort = useRef<AbortController | null>(null);
  const root = useRef<HTMLDivElement>(null);
  const input = useRef<HTMLInputElement>(null);
  useEffect(() => () => abort.current?.abort(), []);
  // a click anywhere else closes it; a request in flight keeps it, so the answer is not lost by accident
  useEffect(() => {
    const down = (e: PointerEvent) => {
      if (!busy && !root.current?.contains(e.target as Node) && !(e.target as Element).closest?.("[data-spark-button]")) onClose();
    };
    document.addEventListener("pointerdown", down);
    return () => document.removeEventListener("pointerdown", down);
  }, [busy, onClose]);

  const off = status.data && !status.data.assistant;
  const noProvider = status.data && status.data.assistant && !status.data.provider;
  const problem = !off && !noProvider ? status.data?.problem : undefined;
  const blocked = off || noProvider;

  const send = async (request = text) => {
    const ask = request.trim();
    if (!ask || busy) return;
    setText(ask);
    setBusy(true);
    setNote(undefined);
    const ac = new AbortController();
    abort.current = ac;
    try {
      const a = await queryApi.write(projectId, { request: ask, query, environment: envId, viz: (viz ?? "") as QueryAnswer["viz"] }, ac.signal);
      if (ac.signal.aborted) return;
      if (a.query) onDone(a);
      else setNote({ tone: "info", text: a.explanation });
    } catch (e) {
      if (ac.signal.aborted) return;
      setNote({ tone: "error", text: errText(e), code: e instanceof ApiError ? e.code : undefined });
    } finally {
      if (abort.current === ac) {
        abort.current = null;
        setBusy(false);
        requestAnimationFrame(() => input.current?.focus());
      }
    }
  };
  const stop = () => {
    abort.current?.abort();
    abort.current = null;
    setBusy(false);
    requestAnimationFrame(() => input.current?.focus());
  };

  const NoteTag = note?.tone === "error" ? "div" : "output"; // a failure interrupts (alert), the model's reason is announced politely
  const chips = hints
    .split("|")
    .map((h) => h.trim())
    .filter(Boolean);
  return (
    <motion.div
      ref={root}
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a non-modal popover attached to the bar; <dialog> would trap focus and dim the page
      role="dialog"
      aria-label="Write the query with AI"
      initial={{ opacity: 0, scale: 0.96, y: -4 }}
      animate={{ opacity: 1, scale: 1, y: 0 }}
      exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.08 } }}
      transition={spring}
      style={{ transformOrigin: "top right" }}
      data-busy={busy || undefined}
      className="k-spark absolute top-full right-0 z-50 mt-1.5 flex w-[min(100%,36rem)] flex-col rounded-xl bg-overlay backdrop-blur-xl"
      onKeyDown={(e) => {
        if (e.key === "Escape") {
          e.preventDefault();
          e.stopPropagation();
          if (busy) stop();
          else onClose();
        }
      }}
    >
      <AnimatePresence>
        {busy && (
          // fades in and out while it keeps moving, so it never jumps
          <motion.span key="run" aria-hidden className="k-spark-run" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={{ duration: 0.4 / speed, ease: "easeOut" }}>
            <i />
            <i />
          </motion.span>
        )}
      </AnimatePresence>
      {blocked ? (
        <div role="alert" className="flex items-center gap-2 p-2 pl-3 text-xs text-fg">
          <Sparkles size={14} className="shrink-0 text-fg-subtle" aria-hidden />
          <p className="min-w-0 flex-1 text-pretty">
            {off
              ? "Writing a query with AI is part of the assistant, which is turned off here. Turn on Assistant (assistant.enabled) in Settings, AI."
              : `Writing a query with AI needs a model: ${status.data?.problem?.replace(/^invalid: /, "") || "no provider is set up yet. Add one (OpenAI, OpenRouter, Anthropic or Gemini) in Settings, AI, Providers"}.`}
          </p>
          <Button size="xs" variant="primary" icon={off ? Settings2 : Plus} onClick={() => openAiSettings(!off)}>
            {off ? "Open AI settings" : "Add provider"}
          </Button>
        </div>
      ) : (
        <>
          <div className="flex h-11 items-center gap-2.5 pr-2 pl-3">
            <span className="grid size-4 shrink-0 place-items-center text-[var(--color-accent)]">{busy ? <Spinner kind="stencil" size={16} /> : <Sparkles size={15} aria-hidden />}</span>
            <div className="relative min-w-0 flex-1">
              <input
                ref={input}
                // oxlint-disable-next-line jsx-a11y/no-autofocus -- the prompt opens to be typed in; focus returns to the query bar when it closes
                autoFocus
                aria-label={query.trim() ? "How should the query change?" : "What should the query show?"}
                value={text}
                disabled={busy}
                onChange={(e) => setText(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && !e.nativeEvent.isComposing) {
                    e.preventDefault();
                    void send();
                  }
                }}
                placeholder={query.trim() ? "Change it: make it a heatmap, only 5xx, per service…" : "What do you want to see? p95 latency by service…"}
                spellCheck={false}
                autoComplete="off"
                className={cn("h-8 w-full bg-transparent text-sm text-fg outline-none placeholder:text-fg-subtle", busy && "opacity-0")}
              />
              {busy && (
                // over the hidden field, so the row keeps its size while the model works
                <output className="absolute inset-0 flex items-center gap-2 text-sm">
                  <span aria-hidden className="k-glimmer k-glimmer-accent">
                    Thinking
                  </span>
                  <span className="sr-only">Writing the query</span>
                  <span className="min-w-0 truncate text-fg-subtle">{text}</span>
                </output>
              )}
            </div>
            {busy ? (
              <IconButton label="Stop" shortcut={["esc"]} size="icon-sm" icon={Square} onClick={stop} className="rounded-full" />
            ) : (
              <button
                type="button"
                aria-label="Write the query"
                title="Write the query (Enter)"
                disabled={!text.trim()}
                onClick={() => void send()}
                className={cn(
                  "grid size-7 shrink-0 cursor-pointer place-items-center rounded-full transition-[background-color,color,scale,opacity] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.9]",
                  text.trim() ? "bg-[var(--color-accent)] text-white hover:scale-105" : "cursor-default bg-tint/[0.06] text-fg-subtle",
                )}
              >
                <ArrowUp size={15} strokeWidth={2.25} aria-hidden />
              </button>
            )}
          </div>
          {note ? (
            <NoteTag role={note.tone === "error" ? "alert" : undefined} className="flex items-start gap-2 border-t border-line px-3 py-2 text-xs">
              <p className={cn("min-w-0 flex-1 text-pretty", note.tone === "error" ? "text-danger" : "text-fg-muted")}>{note.text}</p>
              {(note.code === "no_provider" || note.code === "assistant_off") && (
                <Button size="xs" icon={note.code === "no_provider" ? Plus : Settings2} onClick={() => openAiSettings(note.code === "no_provider")}>
                  {note.code === "no_provider" ? "Add provider" : "Open AI settings"}
                </Button>
              )}
            </NoteTag>
          ) : problem ? (
            <output className="block border-t border-line px-3 py-2 text-xs text-pretty text-[var(--color-warning)]">{problem}</output>
          ) : (
            chips.length > 0 && (
              // one row that scrolls sideways, so the popup keeps its height however many there are
              <div className="flex items-center gap-1 overflow-x-auto border-t border-line px-2 py-1.5 [scrollbar-width:none]">
                {chips.map((c, i) => (
                  <motion.button
                    key={c}
                    type="button"
                    disabled={busy}
                    onClick={() => void send(c)}
                    initial={{ opacity: 0, y: 4, scale: 0.96 }}
                    animate={{ opacity: 1, y: 0, scale: 1 }}
                    transition={{ ...bouncy, delay: i * 0.03 }}
                    className="h-6 shrink-0 cursor-pointer rounded-md bg-tint/[0.05] px-2 text-2xs whitespace-nowrap text-fg-muted transition-[background-color,color,opacity] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.1] hover:text-fg active:scale-[0.96] disabled:cursor-default disabled:opacity-50"
                  >
                    {c}
                  </motion.button>
                ))}
              </div>
            )
          )}
          <div className="flex h-7 items-center gap-2 border-t border-line px-3 text-2xs text-fg-subtle">
            <span className="min-w-0 flex-1 truncate">
              {query.trim() ? (
                <>
                  Changes <code className="font-mono text-fg-muted">{query.trim()}</code>
                </>
              ) : (
                "Writes a new query"
              )}
            </span>
            <span className="flex shrink-0 items-center gap-1">
              <Kbd keys={["enter"]} /> write <Kbd keys={["esc"]} className="ml-1" /> close
            </span>
          </div>
        </>
      )}
    </motion.div>
  );
}
