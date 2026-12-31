// The assistant's composer (Linear's agent panel is the model): a roomy box,
// "+" and send at its bottom right, and an @ menu that mentions what this
// environment and project hold (D453): services, volumes, environments and
// projects from what the browser has, the rest from the server while the menu
// is open. The menu is a WAI-ARIA combobox listbox: focus stays in the
// textarea, Up/Down move, Enter or Tab picks, Esc closes (and only the menu).
// Mentions in the text are tinted, and Backspace takes a whole one.
// Files attach from "+" › Attach files…, by pasting (an image from the
// clipboard), or by dropping them anywhere on the panel; their chips sit
// above the text (AttachmentChips.tsx).
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { ArrowUp, AtSign, MessageSquarePlus, Paperclip, Plus, Square } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { flushSync } from "react-dom";
import { envQuery, useProjects } from "@/api/queries";
import { whole } from "@/data/ha/parts";
import { cn } from "@/lib/cn";
import { useDebounced } from "@/lib/debounced";
import { useReduce, useSpring } from "@/lib/motion";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { IconButton } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { filesOf, sendBlock } from "./attachments";
import { DraftChips } from "./AttachmentChips";
import { assistantApi } from "./api";
import { mentionAt } from "./logic";
import { iconOf, insertMentionOf, kindGroups, kindName, kindOrder, partsOf, type Mention, type MentionKind } from "./mentions";
import { kindIcon, MentionMarks } from "./MentionText";
import { attachFiles, newConversation, placed, placeDraft, send, setDraft, stop, useAssistant } from "./store";

type Where = { environmentId?: string; projectId?: string };
interface Mentionable extends Mention {
  key: string;
  name: string;
  hint?: string;
  row: ReactNode;
}

/** Most rows a group shows in the @ menu (typing narrows it); the server's kinds have assistant.mentions.results. */
const PER_GROUP = 6;
/** Traces are searched in a store of their own, which may be slow: they come by themselves. */
const SERVED = kindOrder.filter((k) => !["service", "volume", "environment", "project", "trace"].includes(k));

const row = (m: Mention, hint?: string): Mentionable => {
  const Icon = kindIcon[m.kind];
  return { ...m, key: `${m.kind}/${m.resourceId ?? ""}/${m.id}`, name: m.name ?? "", hint, row: m.icon ? <ResourceIcon icon={iconOf(m)} name={m.name} size={14} /> : <Icon size={14} className="text-fg-muted" /> };
};

/** What the browser already has. */
function useLocal(w: Where): Mentionable[] {
  const projects = useProjects().data;
  const env = useQuery({ ...envQuery(w.environmentId ?? ""), enabled: !!w.environmentId }).data;
  const here = { environmentId: w.environmentId, projectId: w.projectId };
  const all = whole(env?.resources ?? []);
  return [
    ...all.filter((r) => r.kind !== "volume").map((r) => row({ kind: "service", id: r.id, name: r.name, icon: r.icon, ...here }, r.kind)),
    ...all.flatMap((r) => (r.kind === "volume" ? [row({ kind: "volume", id: r.id, name: r.name, ...here })] : r.volumes.map((v) => row({ kind: "volume", id: v.id, name: v.name, ...here }, r.name)))),
    ...(projects?.environments ?? []).filter((e) => e.projectId === w.projectId).map((e) => row({ kind: "environment", id: e.id, name: e.name, environmentId: e.id, projectId: e.projectId })),
    ...(projects?.projects ?? []).map((p) => row({ kind: "project", id: p.id, name: p.name, icon: p.icon, projectId: p.id })),
  ];
}

const holds = (m: Mention, q: string) => !!m.name?.toLowerCase().includes(q.toLowerCase());

/** The server's matches, asked for only while the menu is open. Until the next answer the last one is narrowed here. */
function useServed(w: Where, query: string | undefined, kinds: MentionKind[], from = 0) {
  const wait = useSetting("ui.assistant.mentions.debounce");
  const settled = useDebounced(query ?? "", wait);
  const q = query ? settled : ""; // opening the menu waits for nothing
  const r = useQuery({
    queryKey: ["assistant", "mentions", w.environmentId ?? "", w.projectId ?? "", kinds, q],
    queryFn: ({ signal }) => assistantApi.mentions({ q, environmentId: w.environmentId, projectId: w.environmentId ? undefined : w.projectId, kinds }, signal),
    enabled: query !== undefined && q.length >= from && !!w.projectId,
    staleTime: 30_000,
    placeholderData: keepPreviousData,
    retry: false, // a menu: what is wrong is better known at once
  });
  const stale = r.isPlaceholderData || q !== query;
  const on = (query?.length ?? 0) >= from;
  return { items: on ? (r.data ?? []).filter((m) => !stale || holds(m, query ?? "")) : [], loading: on && !r.error && (r.isFetching || stale) && !!w.projectId, error: on ? r.error : null };
}

function useMentionables(w: Where, query: string | undefined) {
  const local = useLocal(w);
  const rest = useServed(w, query, SERVED);
  const traces = useServed(w, query, ["trace"], 2);
  const q = (query ?? "").toLowerCase();
  const starts = (m: Mention) => (m.name?.toLowerCase().startsWith(q) ? 0 : 1);
  const all = [...local.filter((m) => holds(m, q)).toSorted((a, b) => starts(a) - starts(b)), ...[...rest.items, ...traces.items].map((m) => row(m, m.resource ?? (m.kind === "metric" ? m.summary : m.environment)))];
  const items = kindOrder.flatMap((k) => {
    const of = all.filter((m) => m.kind === k);
    return local.some((m) => m.kind === k) ? of.slice(0, PER_GROUP) : of;
  });
  return { items, some: local.length > 0 || !!w.projectId, loading: rest.loading || traces.loading, error: rest.error ?? traces.error };
}

function MentionMenu({ id, items, active, query, loading, error, onHover, onPick }: { id: string; items: Mentionable[]; active: number; query: string; loading: boolean; error: unknown; onHover(m: Mentionable): void; onPick(m: Mentionable): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const list = useRef<HTMLDivElement>(null);
  useEffect(() => {
    list.current?.querySelector<HTMLElement>(`[data-index="${active}"]`)?.scrollIntoView({ block: "nearest" });
  }, [active]);
  return (
    <motion.div
      initial={{ opacity: 0, y: reduce ? 0 : 6, scale: reduce ? 1 : 0.98 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      exit={{ opacity: 0, y: reduce ? 0 : 4, scale: reduce ? 1 : 0.98, transition: { duration: 0.1 } }}
      transition={spring}
      style={{ originY: 1 }}
      className="absolute inset-x-2.5 bottom-full z-10 mb-1.5 overflow-hidden rounded-[12px] bg-overlay shadow-[0_0_0_1px_var(--color-line),0_16px_40px_color-mix(in_oklab,var(--color-shadow)_45%,transparent)] backdrop-blur-xl"
    >
      <div ref={list} /* one height, so nothing moves under the pointer while more is found */ className="h-72 max-h-[45dvh] overflow-y-auto overscroll-contain p-1">
      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a combobox popup (WAI-ARIA APG): focus stays in the textarea, a <select> can't */}
      <div id={id} role="listbox" aria-label="Mention" aria-busy={loading}>
        {items.map((m, i) => (
          <div key={m.key}>
            {(i === 0 || items[i - 1]!.kind !== m.kind) && (
              <>
                {i > 0 && <div className="mx-1.5 my-1 h-px bg-line" />}
                <div className="px-2.5 pt-1.5 pb-1 text-[11.5px] font-medium text-fg-subtle">{kindGroups[m.kind]}</div>
              </>
            )}
            {/* oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/interactive-supports-focus -- keys reach it through the textarea (aria-activedescendant) */}
            <div
              id={`${id}-${i}`}
              data-index={i}
              // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- an option of the combobox popup above
              role="option"
              aria-label={`${m.name}, ${kindName[m.kind]}${m.hint ? `, ${m.hint}` : ""}`}
              aria-selected={i === active}
              // Keep focus (and the caret) in the textarea.
              onMouseDown={(e) => e.preventDefault()}
              onMouseMove={() => i !== active && onHover(m)}
              onClick={() => onPick(m)}
              className={cn("flex h-8 cursor-default items-center gap-2.5 rounded-[8px] px-2.5 text-[13px] text-fg transition-colors duration-100", i === active && "bg-tint/[0.08]")}
            >
              <span className="grid size-4 shrink-0 place-items-center">{m.row}</span>
              <span className="min-w-0 truncate font-medium">{m.name}</span>
              {m.hint && <span className="max-w-[45%] shrink-0 truncate rounded-full bg-surface-3 px-1.5 text-[11px] leading-[18px] text-fg-subtle">{m.hint}</span>}
            </div>
          </div>
        ))}
        </div>
        <div aria-live="polite" className="text-[12.5px] text-fg-subtle *:px-2.5 *:py-2">
          {loading ? <div>Searching…</div> : items.length === 0 && !error && <div>{query ? `Nothing called “${query}” here` : "Nothing to mention yet"}</div>}
          {!!error && <div className="text-pretty text-danger">Not everything could be searched. {errText(error)}</div>}
        </div>
      </div>
    </motion.div>
  );
}

/** The textarea and the marks over it set their letters alike. */
const field = "bg-transparent px-3 pt-2.5 pb-1 text-[13px] leading-[1.5] [font-family:'Kild_At',var(--font-sans)] [word-spacing:1.5px]"; // a wider @ and space: a mark has room for its icon, and beside the word before it

/** here: the environment the page stands for, also on a page of the whole project; where: what is open, sent with the message. */
export function Composer({ disabled, where, here, model, inputs }: { disabled: string | false; where: Where; here: Where; model?: string; inputs?: readonly string[] | null }) {
  const s = useAssistant();
  const enterSends = useSetting("ui.assistant.enter_sends");
  const ref = useRef<HTMLTextAreaElement>(null);
  const picker = useRef<HTMLInputElement>(null);
  const listId = useId();
  const marks = useRef<HTMLDivElement>(null);
  const [at, setAt] = useState<{ start: number; query: string } | null>(null);
  const found = useMentionables(here, at?.query);
  const items = at ? found.items : [];
  // By key: what the server finds later comes in between.
  const [picked, setPicked] = useState<string>();
  const active = Math.max(0, items.findIndex((m) => m.key === picked));
  const menuOpen = !!at && found.some;
  useEffect(placeDraft, [here.projectId, here.environmentId]);
  useEffect(() => {
    const el = ref.current;
    const writing = el === document.activeElement; // the caret is where they put it
    el?.focus();
    if (!el || (writing && !s.atEnd)) return;
    el.setSelectionRange(el.value.length, el.value.length);
    el.scrollTop = el.scrollHeight;
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- focus whenever the store asks to
  }, [s.focus]);

  const caretTo = (pos: number) =>
    requestAnimationFrame(() => {
      ref.current?.focus();
      ref.current?.setSelectionRange(pos, pos);
    });
  const track = (text: string, caret: number) => {
    let m = mentionAt(text, caret);
    // Names have spaces too: the menu stays while one it shows goes on like that.
    const more = at && !m && text[at.start] === "@" && caret > at.start ? text.slice(at.start + 1, caret) : "";
    if (at && more && !more.includes("@") && items.some((i) => holds(i, more))) m = { start: at.start, query: more };
    setAt(m);
    if (m?.query !== at?.query) setPicked(undefined);
  };
  const pick = (m: Mentionable) => {
    if (!at) return;
    const caret = ref.current?.selectionStart ?? s.draft.length;
    const { key: _k, hint: _h, row: _r, ...thing } = m;
    const r = insertMentionOf(s.draft, s.mentions, placed(thing), here, at.start, caret);
    // At once, not a frame later: letters typed meanwhile would land before the caret.
    flushSync(() => {
      setDraft(r.text, r.mentions);
      setAt(null);
    });
    ref.current?.focus();
    ref.current?.setSelectionRange(r.caret, r.caret);
  };
  const startMention = () => {
    const el = ref.current;
    const caret = el?.selectionStart ?? s.draft.length;
    const before = s.draft.slice(0, caret);
    const ins = before && !/\s$/.test(before) ? " @" : "@";
    const text = before + ins + s.draft.slice(caret);
    setDraft(text);
    setAt({ start: caret + ins.length - 1, query: "" });
    setPicked(undefined);
    caretTo(caret + ins.length);
  };
  const block = sendBlock(s.drafts, inputs, model);
  const hasFiles = s.drafts.some((d) => d.status === "ready");
  const ready = (!!s.draft.trim() || hasFiles) && !disabled && !block;
  const submit = () => {
    setAt(null);
    if (ready) void send(s.draft, where);
  };

  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.nativeEvent.isComposing) return; // the keys are the input method's
    if (menuOpen) {
      const n = items.length;
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        if (n) setPicked(items[(active + (e.key === "ArrowDown" ? 1 : n - 1)) % n]!.key);
        return;
      }
      if ((e.key === "Enter" || e.key === "Tab") && n) {
        e.preventDefault();
        pick(items[active] ?? items[0]!);
        return;
      }
      if ((e.key === "Enter" || e.key === "Tab") && found.loading) return e.preventDefault(); // it is about to be found
      if (e.key === "Escape") {
        // Closes the menu, not the panel.
        e.preventDefault();
        e.stopPropagation();
        setAt(null);
        return;
      }
    }
    if (e.key === "Backspace" && !e.altKey && !e.metaKey && !e.ctrlKey) {
      // Behind a mention it takes the whole of it: selected here, deleted by the browser, so undo knows it.
      const { selectionStart: from, selectionEnd: to } = e.currentTarget;
      const m = from === to && partsOf(s.draft, s.mentions).find((p) => p.mention && p.start + p.text.length === from);
      if (m) e.currentTarget.setSelectionRange(m.start, from);
      return;
    }
    if (e.key !== "Enter") return;
    if (enterSends ? !e.shiftKey : e.metaKey || e.ctrlKey) {
      e.preventDefault();
      submit();
    }
  };

  const plus: MenuEntry[] = [
    { kind: "item", label: "Mention…", icon: AtSign, shortcut: ["@"], disabled: found.some ? false : "Nothing to mention yet", onSelect: startMention },
    { kind: "item", label: "Attach files…", icon: Paperclip, onSelect: () => picker.current?.click() },
    { kind: "separator" },
    { kind: "item", label: "New chat", icon: MessageSquarePlus, onSelect: newConversation },
  ];

  return (
    <div className="relative shrink-0 px-2.5 pb-2.5">
      <AnimatePresence>
        {menuOpen && <MentionMenu id={listId} items={items} active={active} query={at!.query} loading={found.loading} error={found.error} onHover={(m) => setPicked(m.key)} onPick={pick} />}
      </AnimatePresence>
      <input
        ref={picker}
        type="file"
        multiple
        hidden
        tabIndex={-1}
        onChange={(e) => {
          attachFiles(e.target.files);
          e.target.value = ""; // picking the same file again still fires
        }}
      />
      <div className="rounded-[12px] bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line)] transition-[box-shadow] duration-[calc(160ms*var(--k-dur,1))] focus-within:shadow-[inset_0_0_0_1px_var(--color-line-strong)]">
        <DraftChips drafts={s.drafts} inputs={inputs} model={model} />
        <div className="relative">
          <textarea
            ref={ref}
            onScroll={(e) => marks.current && (marks.current.scrollTop = e.currentTarget.scrollTop)}
            rows={2}
            value={s.draft}
            disabled={!!disabled}
            onChange={(e) => (setDraft(e.target.value), track(e.target.value, e.target.selectionStart))}
            onSelect={(e) => menuOpen && track(e.currentTarget.value, e.currentTarget.selectionStart)}
            onBlur={() => setAt(null)}
            onKeyDown={onKey}
            onPaste={(e) => {
              // Files alone (a screenshot): attach them. With text too (a cell from a spreadsheet), the text wins.
              const files = filesOf(e.clipboardData.files);
              if (!files.length || e.clipboardData.getData("text/plain")) return;
              e.preventDefault();
              attachFiles(files);
            }}
            placeholder={disabled || (s.items.length ? "Reply…" : "What would you like to work on or ask about?")}
            aria-label="Message the assistant"
            // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a multi-line combobox: the @ menu
            role="combobox"
            aria-autocomplete="list"
            aria-expanded={menuOpen}
            aria-controls={menuOpen ? listId : undefined}
            aria-activedescendant={menuOpen && items.length ? `${listId}-${active}` : undefined}
            className={cn(field, "relative field-sizing-content block max-h-[220px] min-h-[52px] w-full resize-none text-fg outline-none placeholder:text-fg-subtle disabled:cursor-not-allowed")}
          />
          <div ref={marks} aria-hidden className={cn(field, "pointer-events-none absolute inset-0 overflow-y-auto wrap-break-word whitespace-pre-wrap text-transparent select-none")}>
            <MentionMarks text={s.draft} mentions={s.mentions} />
          </div>
        </div>
        <div className="flex items-center justify-end gap-1 px-2 pb-2">
          <DropdownMenu side="top" align="end" entries={plus} trigger={<IconButton label="Add" icon={Plus} size="icon-sm" className="rounded-full" disabled={!!disabled} />} />
          {s.streaming ? (
            <IconButton label="Stop" icon={Square} variant="secondary" size="icon-sm" onClick={stop} className="rounded-full [&_svg]:size-3" />
          ) : (
            <IconButton
              label={block || "Send"}
              shortcut={block ? undefined : enterSends ? ["enter"] : ["mod", "enter"]}
              icon={ArrowUp}
              size="icon-sm"
              disabled={!ready}
              onClick={submit}
              className={cn(
                "rounded-full transition-[background-color,color,scale] active:scale-90",
                ready ? "bg-accent text-on-accent hover:not-disabled:bg-accent hover:not-disabled:text-on-accent" : "bg-surface-3 text-fg-subtle disabled:opacity-100",
              )}
            />
          )}
        </div>
      </div>
    </div>
  );
}
