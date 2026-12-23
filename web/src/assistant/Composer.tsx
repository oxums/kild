// The assistant's composer (Linear's agent panel is the model): a roomy box,
// "+" and send at its bottom right, and an @ menu that mentions this
// environment's services, the project's environments and your projects.
// The menu is a WAI-ARIA combobox listbox: focus stays in the textarea,
// Up/Down move, Enter or Tab picks, Esc closes (and only the menu).
// Files attach from "+" › Attach files…, by pasting (an image from the
// clipboard), or by dropping them anywhere on the panel; their chips sit
// above the text (AttachmentChips.tsx).
import { useQuery } from "@tanstack/react-query";
import { ArrowUp, AtSign, Layers, MessageSquarePlus, Paperclip, Plus, Square } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { envQuery, useProjects } from "@/api/queries";
import { whole } from "@/data/ha/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { useSetting } from "@/settings/store";
import { IconButton } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { filesOf, sendBlock } from "./attachments";
import { DraftChips } from "./AttachmentChips";
import { insertMention, mentionAt } from "./logic";
import { attachFiles, newConversation, send, setDraft, stop, useAssistant } from "./store";

type Where = { environmentId?: string; projectId?: string };
interface Mentionable {
  key: string;
  name: string;
  group: string;
  hint?: string;
  icon: ReactNode;
}

/** Most rows a group shows in the @ menu (typing narrows it). */
const PER_GROUP = 6;

function useMentionables(w: Where): Mentionable[] {
  const projects = useProjects().data;
  const env = useQuery({ ...envQuery(w.environmentId ?? ""), enabled: !!w.environmentId }).data;
  const out: Mentionable[] = [];
  for (const r of whole(env?.resources ?? [])) out.push({ key: r.id, name: r.name, group: "Services", hint: r.kind, icon: <ResourceIcon icon={r.icon} name={r.name} size={14} /> });
  for (const e of projects?.environments ?? [])
    if (e.projectId === w.projectId) out.push({ key: e.id, name: e.name, group: "Environments", icon: <Layers size={14} className="text-fg-muted" /> });
  for (const p of projects?.projects ?? []) out.push({ key: p.id, name: p.name, group: "Projects", icon: <ResourceIcon icon={p.icon} name={p.name} size={14} /> });
  return out;
}

function filterMentions(all: Mentionable[], query: string): Mentionable[] {
  const q = query.toLowerCase();
  const count = new Map<string, number>();
  return all.filter((m) => {
    if (!m.name.toLowerCase().includes(q)) return false;
    const n = (count.get(m.group) ?? 0) + 1;
    count.set(m.group, n);
    return n <= PER_GROUP;
  });
}

function MentionMenu({ id, items, active, query, onHover, onPick }: { id: string; items: Mentionable[]; active: number; query: string; onHover(i: number): void; onPick(m: Mentionable): void }) {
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
      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a combobox popup (WAI-ARIA APG): focus stays in the textarea, a <select> can't */}
      <div ref={list} id={id} role="listbox" aria-label="Mention" className="max-h-72 overflow-y-auto overscroll-contain p-1">
        {items.length === 0 && <div className="px-2.5 py-2 text-[12.5px] text-fg-subtle">Nothing called “{query}” here</div>}
        {items.map((m, i) => (
          <div key={m.key}>
            {(i === 0 || items[i - 1]!.group !== m.group) && (
              <>
                {i > 0 && <div className="mx-1.5 my-1 h-px bg-line" />}
                <div className="px-2.5 pt-1.5 pb-1 text-[11.5px] font-medium text-fg-subtle">{m.group}</div>
              </>
            )}
            {/* oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/interactive-supports-focus -- keys reach it through the textarea (aria-activedescendant) */}
            <div
              id={`${id}-${i}`}
              data-index={i}
              // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- an option of the combobox popup above
              role="option"
              aria-selected={i === active}
              // Keep focus (and the caret) in the textarea.
              onMouseDown={(e) => e.preventDefault()}
              onMouseMove={() => i !== active && onHover(i)}
              onClick={() => onPick(m)}
              className={cn("flex h-8 cursor-default items-center gap-2.5 rounded-[8px] px-2.5 text-[13px] text-fg transition-colors duration-100", i === active && "bg-tint/[0.08]")}
            >
              <span className="grid size-4 shrink-0 place-items-center">{m.icon}</span>
              <span className="truncate font-medium">{m.name}</span>
              {m.hint && <span className="shrink-0 rounded-full bg-surface-3 px-1.5 text-[11px] leading-[18px] text-fg-subtle">{m.hint}</span>}
            </div>
          </div>
        ))}
      </div>
    </motion.div>
  );
}

export function Composer({ disabled, where, model, inputs }: { disabled: string | false; where: Where; model?: string; inputs?: readonly string[] | null }) {
  const s = useAssistant();
  const enterSends = useSetting("ui.assistant.enter_sends");
  const ref = useRef<HTMLTextAreaElement>(null);
  const picker = useRef<HTMLInputElement>(null);
  const listId = useId();
  const all = useMentionables(where);
  const [at, setAt] = useState<{ start: number; query: string } | null>(null);
  const [active, setActive] = useState(0);
  const items = at ? filterMentions(all, at.query) : [];
  const menuOpen = !!at && all.length > 0;
  // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- focus whenever the store asks to
  useEffect(() => ref.current?.focus(), [s.focus]);

  const caretTo = (pos: number) =>
    requestAnimationFrame(() => {
      ref.current?.focus();
      ref.current?.setSelectionRange(pos, pos);
    });
  const track = (text: string, caret: number) => {
    const m = mentionAt(text, caret);
    setAt(m);
    if (m?.query !== at?.query) setActive(0);
  };
  const pick = (m: Mentionable) => {
    if (!at) return;
    const caret = ref.current?.selectionStart ?? s.draft.length;
    const r = insertMention(s.draft, at.start, caret, m.name);
    setDraft(r.text);
    setAt(null);
    caretTo(r.caret);
  };
  const startMention = () => {
    const el = ref.current;
    const caret = el?.selectionStart ?? s.draft.length;
    const before = s.draft.slice(0, caret);
    const ins = before && !/\s$/.test(before) ? " @" : "@";
    const text = before + ins + s.draft.slice(caret);
    setDraft(text);
    setAt({ start: caret + ins.length - 1, query: "" });
    setActive(0);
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
    if (menuOpen) {
      const n = items.length;
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        if (n) setActive((a) => (a + (e.key === "ArrowDown" ? 1 : n - 1)) % n);
        return;
      }
      if ((e.key === "Enter" || e.key === "Tab") && n) {
        e.preventDefault();
        pick(items[active] ?? items[0]!);
        return;
      }
      if (e.key === "Escape") {
        // Closes the menu, not the panel.
        e.preventDefault();
        e.stopPropagation();
        setAt(null);
        return;
      }
    }
    if (e.key !== "Enter" || e.nativeEvent.isComposing) return;
    if (enterSends ? !e.shiftKey : e.metaKey || e.ctrlKey) {
      e.preventDefault();
      submit();
    }
  };

  const plus: MenuEntry[] = [
    { kind: "item", label: "Mention…", icon: AtSign, shortcut: ["@"], disabled: all.length ? false : "Nothing to mention yet", onSelect: startMention },
    { kind: "item", label: "Attach files…", icon: Paperclip, onSelect: () => picker.current?.click() },
    { kind: "separator" },
    { kind: "item", label: "New chat", icon: MessageSquarePlus, onSelect: newConversation },
  ];

  return (
    <div className="relative shrink-0 px-2.5 pb-2.5">
      <AnimatePresence>
        {menuOpen && <MentionMenu id={listId} items={items} active={active} query={at!.query} onHover={setActive} onPick={pick} />}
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
        <textarea
          ref={ref}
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
          className="field-sizing-content block max-h-[220px] min-h-[52px] w-full resize-none bg-transparent px-3 pt-2.5 pb-1 text-[13px] leading-[1.5] text-fg outline-none placeholder:text-fg-subtle disabled:cursor-not-allowed"
        />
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
