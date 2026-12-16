// The assistant panel (docs/10 "Assistant", D106): docked at the right over
// any screen, it never blocks the canvas. Replies stream in; each tool call
// is one compact chip that expands to its input and result. The assistant
// can stage changes but never apply them, which the header says and the
// server enforces; when it staged something, a callout opens the review.
// Context menus on messages, chips and conversations carry the primary
// actions, which are also buttons. Springs from ui.motion.*.
import { useQuery } from "@tanstack/react-query";
import { ArrowUp, ChevronDown, Copy, FileStack, MessageSquarePlus, MoreHorizontal, Pencil, Pin, PinOff, RotateCcw, ShieldCheck, Sparkles, Square, Trash2, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { runAction } from "@/actions/registry";
import { useAppContext } from "@/app/context";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { useSpring } from "@/lib/motion";
import { copy } from "@/sandboxes/actions";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { assistantApi, type ConversationView } from "./api";
import { changedDraft, suggestionsOf, type ItemUI } from "./logic";
import { Markdown } from "./Markdown";
import { ToolChip } from "./ToolChip";
import { closeAssistant, forget, loadConversation, newConversation, qks, renamed, send, setDraft, stop, useAssistant } from "./store";

function useWhere() {
  const c = useAppContext();
  return { environmentId: c.envId || undefined, projectId: c.projectId || undefined };
}

async function reviewChanges(projectId?: string, envId?: string) {
  if (projectId && envId && !router.state.location.pathname.endsWith(`/e/${envId}`)) {
    await router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId, envId } });
  }
  // The canvas mounts on the next frame after navigating.
  requestAnimationFrame(() => {
    try {
      runAction("canvas.review");
    } catch {
      // not on a canvas: the Changes bar is there to click
    }
  });
}

async function deleteConversation(v: { id: string; title: string }) {
  const ok = await confirm({ title: `Delete “${v.title}”?`, body: "The conversation is deleted for good. Changes it staged stay in your draft.", confirmLabel: "Delete conversation", danger: true });
  if (!ok) return;
  await toast.promise(assistantApi.remove(v.id), {
    loading: "Deleting the conversation…",
    success: () => (forget(v.id), void queryClient.invalidateQueries({ queryKey: qks.list }), { title: "Conversation deleted" }),
    error: "Couldn't delete the conversation",
  });
}

async function pin(v: ConversationView, pinned: boolean) {
  try {
    await assistantApi.update(v.id, { pinned });
    void queryClient.invalidateQueries({ queryKey: qks.list });
  } catch (e) {
    toast({ title: pinned ? "Couldn't pin it" : "Couldn't unpin it", description: errText(e), tone: "danger" });
  }
}

function conversationEntries(list: ConversationView[], current?: string): MenuEntry[] {
  const out: MenuEntry[] = [{ kind: "item", label: "New conversation", icon: MessageSquarePlus, onSelect: newConversation }];
  if (list.length) out.push({ kind: "separator" }, { kind: "label", label: "Recent" });
  for (const v of list.slice(0, 30)) {
    out.push({
      kind: "submenu",
      label: (v.pinned ? "📌 " : "") + v.title,
      items: [
        { kind: "item", label: "Open", checked: v.id === current, onSelect: () => void loadConversation(v.id) },
        v.pinned ? { kind: "item", label: "Unpin", icon: PinOff, onSelect: () => void pin(v, false) } : { kind: "item", label: "Pin", icon: Pin, onSelect: () => void pin(v, true) },
        { kind: "separator" },
        { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void deleteConversation(v) },
      ],
    });
  }
  return out;
}

function Message({ it, last, streaming, onRetry }: { it: ItemUI; last: boolean; streaming: boolean; onRetry(): void }) {
  const spring = useSpring("bouncy");
  const menu = useContextMenu((): MenuEntry[] => [
    { kind: "item", label: "Copy text", icon: Copy, disabled: it.text ? false : "Nothing to copy", onSelect: () => copy(it.text, "Text") },
    ...(it.role === "user" ? [{ kind: "item", label: "Ask again", icon: RotateCcw, disabled: streaming ? "Wait for the answer" : false, onSelect: onRetry } satisfies MenuEntry] : []),
  ]);
  if (it.role === "user") {
    return (
      <motion.div initial={{ opacity: 0, y: 8, scale: 0.98 }} animate={{ opacity: 1, y: 0, scale: 1 }} transition={spring} className="flex justify-end" onContextMenu={menu}>
        <div className="max-w-[85%] rounded-[14px] rounded-br-[5px] bg-surface-3 px-3 py-1.5 whitespace-pre-wrap text-fg">{it.text}</div>
      </motion.div>
    );
  }
  return (
    <motion.div initial={{ opacity: 0, y: 6 }} animate={{ opacity: 1, y: 0 }} transition={spring} className="space-y-2 text-fg-muted" onContextMenu={menu}>
      {it.tools.length > 0 && (
        <div className="flex flex-wrap gap-1.5">
          {it.tools.map((t) => (
            <ToolChip key={t.id} t={t} />
          ))}
        </div>
      )}
      {it.text && (
        <div className="leading-[1.55] text-fg">
          <Markdown text={it.text} />
        </div>
      )}
      {last && streaming && !it.text && it.tools.every((t) => !t.pending) && <span className="inline-block size-1.5 animate-pulse rounded-full bg-fg-subtle" aria-label="Thinking" />}
      {it.error && (
        <div role="alert" className="rounded-md border border-crashed/30 bg-crashed/[0.08] px-2.5 py-1.5 text-[12px] text-crashed">
          {it.error}
        </div>
      )}
    </motion.div>
  );
}

function Composer({ disabled }: { disabled: string | false }) {
  const s = useAssistant();
  const w = useWhere();
  const enterSends = useSetting("ui.assistant.enter_sends");
  const ref = useRef<HTMLTextAreaElement>(null);
  // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- focus whenever the store asks to
  useEffect(() => ref.current?.focus(), [s.focus]);
  const submit = () => void send(s.draft, w);
  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key !== "Enter" || e.nativeEvent.isComposing) return;
    if (enterSends ? !e.shiftKey : e.metaKey || e.ctrlKey) {
      e.preventDefault();
      submit();
    }
  };
  return (
    <div className="border-t border-line p-3">
      <div className="flex items-end gap-2 rounded-[14px] border border-line bg-surface-2 py-1.5 pr-1.5 pl-3 transition-[border-color] duration-[calc(160ms*var(--k-dur,1))] focus-within:border-line-strong">
        <textarea
          ref={ref}
          rows={1}
          value={s.draft}
          disabled={!!disabled}
          onChange={(e) => setDraft(e.target.value)}
          onKeyDown={onKey}
          placeholder={disabled || (w.environmentId ? "Ask, or say what to change…" : "Ask about your projects…")}
          aria-label="Message the assistant"
          className="field-sizing-content max-h-[180px] min-h-[24px] flex-1 resize-none bg-transparent py-1 text-[13px] text-fg outline-none placeholder:text-fg-subtle disabled:cursor-not-allowed"
        />
        {s.streaming ? (
          <IconButton label="Stop" icon={Square} variant="secondary" size="icon-sm" onClick={stop} className="rounded-full" />
        ) : (
          <IconButton label="Send" icon={ArrowUp} variant="primary" size="icon-sm" disabled={!s.draft.trim() || !!disabled} onClick={submit} className="rounded-full" />
        )}
      </div>
    </div>
  );
}

export function AssistantPanel() {
  const s = useAssistant();
  const c = useAppContext();
  const w = useWhere();
  const width = useSetting("ui.assistant.width");
  const suggestions = suggestionsOf(useSetting("ui.assistant.suggestions"));
  const gentle = useSpring("gentle");
  const status = useQuery({ queryKey: qks.status(w.environmentId, w.projectId), queryFn: () => assistantApi.status(w), staleTime: 30_000, enabled: s.open });
  const list = useQuery({ queryKey: qks.list, queryFn: () => assistantApi.list(), staleTime: 30_000, enabled: s.open });
  const scroller = useRef<HTMLDivElement>(null);
  const stick = useRef(true);
  const [renaming, setRenaming] = useState(false);

  useEffect(() => {
    const el = scroller.current;
    if (el && stick.current) el.scrollTo({ top: el.scrollHeight });
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- follow the conversation as it grows
  }, [s.items]);

  const problem = status.data?.problem || (status.data && !status.data.assistant ? "The assistant is turned off here. Turn on assistant.enabled in Settings → AI." : "");
  const disabled: string | false = problem ? "Set up a model provider first" : false;
  const current = list.data?.find((v) => v.id === s.conversationId);
  const lastUser = [...s.items].reverse().find((i) => i.role === "user");

  const headerEntries = (): MenuEntry[] => [
    { kind: "item", label: "New conversation", icon: MessageSquarePlus, onSelect: newConversation },
    { kind: "item", label: "Rename…", icon: Pencil, disabled: s.conversationId ? false : "Send a message first", onSelect: () => setRenaming(true) },
    ...(current ? [current.pinned ? { kind: "item" as const, label: "Unpin", icon: PinOff, onSelect: () => void pin(current, false) } : { kind: "item" as const, label: "Pin", icon: Pin, onSelect: () => void pin(current, true) }] : []),
    { kind: "separator" },
    { kind: "item", label: "Delete conversation…", icon: Trash2, danger: true, disabled: s.conversationId ? false : "Nothing to delete", onSelect: () => void deleteConversation({ id: s.conversationId!, title: s.title ?? "this conversation" }) },
    { kind: "item", label: "Close", icon: X, shortcut: ["mod", "j"], onSelect: closeAssistant },
  ];
  const headerMenu = useContextMenu(headerEntries);

  const saveTitle = async (title: string) => {
    setRenaming(false);
    if (!s.conversationId || !title.trim() || title === s.title) return;
    try {
      renamed(await assistantApi.update(s.conversationId, { title: title.trim() }));
      void queryClient.invalidateQueries({ queryKey: qks.list });
    } catch (e) {
      toast({ title: "Couldn't rename it", description: errText(e), tone: "danger" });
    }
  };

  return (
    <AnimatePresence>
      {s.open && (
        <motion.aside
          key="assistant"
          initial={{ x: width + 24, opacity: 0.6 }}
          animate={{ x: 0, opacity: 1 }}
          exit={{ x: width + 24, opacity: 0 }}
          transition={gentle}
          style={{ width }}
          onKeyDown={(e) => e.key === "Escape" && !e.defaultPrevented && closeAssistant()}
          aria-label="Assistant"
          className="fixed top-14 right-2 bottom-2 z-40 flex flex-col overflow-hidden rounded-lg border border-line bg-surface text-[13px] shadow-float"
        >
          <header className="flex h-11 shrink-0 items-center gap-1 border-b border-line pr-1.5 pl-3" onContextMenu={headerMenu}>
            <Sparkles size={15} className="shrink-0 text-accent" aria-hidden />
            {renaming ? (
              <input
                autoFocus
                defaultValue={s.title}
                aria-label="Conversation title"
                onBlur={(e) => void saveTitle(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") void saveTitle(e.currentTarget.value);
                  if (e.key === "Escape") {
                    e.preventDefault();
                    setRenaming(false);
                  }
                }}
                className="k-ring min-w-0 flex-1 rounded-xs bg-surface-2 px-1.5 py-0.5 font-medium text-fg outline-none"
              />
            ) : (
              <DropdownMenu
                entries={conversationEntries(list.data ?? [], s.conversationId)}
                trigger={
                  <button type="button" className="k-ring flex min-w-0 flex-1 items-center gap-1 rounded-xs px-1.5 py-0.5 text-left font-medium text-fg hover:bg-tint/[0.05]">
                    <span className="truncate">{s.title ?? "Assistant"}</span>
                    <ChevronDown size={13} className="shrink-0 text-fg-subtle" />
                  </button>
                }
              />
            )}
            <IconButton label="New conversation" icon={MessageSquarePlus} size="icon-sm" onClick={newConversation} />
            <DropdownMenu align="end" entries={headerEntries()} trigger={<IconButton label="More" icon={MoreHorizontal} size="icon-sm" />} />
            <IconButton label="Close" shortcut={["mod", "j"]} icon={X} size="icon-sm" onClick={closeAssistant} />
          </header>

          <div className="flex shrink-0 items-center gap-1.5 border-b border-line px-3 py-1.5 text-[11.5px] text-fg-subtle">
            <ShieldCheck size={12} className="text-live" aria-hidden />
            <span title="It acts as you through a credential that can read and stage, never apply. The server refuses anything else.">Stages changes for your review, never applies them</span>
            {status.data?.model && <span className="ml-auto truncate font-mono">{status.data.model}</span>}
          </div>

          <div
            ref={scroller}
            onScroll={(e) => {
              const el = e.currentTarget;
              stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
            }}
            className="min-h-0 flex-1 space-y-4 overflow-y-auto px-3 py-3"
          >
            {problem && (
              <div role="alert" className="rounded-md border border-warning/30 bg-warning/[0.08] px-3 py-2 text-[12.5px] text-fg">
                {problem}
              </div>
            )}
            {s.items.length === 0 && !problem && (
              <div className="pt-6">
                <div className="mb-3 text-center text-[12.5px] text-fg-subtle">{c.envId ? "Ask about this environment, or say what to add." : "Ask anything about your projects."}</div>
                <div className="flex flex-col gap-1.5">
                  {suggestions.map((q, i) => (
                    <motion.button
                      key={q}
                      type="button"
                      initial={{ opacity: 0, y: 6 }}
                      animate={{ opacity: 1, y: 0 }}
                      transition={{ ...gentle, delay: i * 0.04 }}
                      onClick={() => void send(q, w)}
                      className="k-ring rounded-md border border-line px-3 py-2 text-left text-fg-muted transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-surface-2 hover:text-fg active:scale-[0.98]"
                    >
                      {q}
                    </motion.button>
                  ))}
                </div>
              </div>
            )}
            {s.items.map((it, i) => (
              <Message key={i} it={it} last={i === s.items.length - 1} streaming={s.streaming} onRetry={() => void send(it.text, w)} />
            ))}
          </div>

          <AnimatePresence>
            {!s.streaming && changedDraft(s.items) && (
              <motion.div
                initial={{ opacity: 0, y: 12, scale: 0.97 }}
                animate={{ opacity: 1, y: 0, scale: 1 }}
                exit={{ opacity: 0, y: 8, scale: 0.98 }}
                transition={gentle}
                className="mx-3 mb-1 flex items-center gap-2 rounded-md border border-staged/40 bg-staged/[0.08] px-3 py-2"
              >
                <FileStack size={14} className="shrink-0 text-staged" aria-hidden />
                <span className="flex-1 text-[12.5px] text-fg">Changes are staged in your draft.</span>
                <Button size="xs" variant="primary" onClick={() => reviewChanges(c.projectId, c.envId)}>
                  Review
                </Button>
              </motion.div>
            )}
          </AnimatePresence>

          <Composer disabled={disabled} />
          {lastUser && !s.streaming && s.items[s.items.length - 1]?.error && (
            <div className="-mt-2 px-3 pb-2">
              <Button size="xs" variant="ghost" icon={RotateCcw} onClick={() => send(lastUser.text, w)}>
                Try again
              </Button>
            </div>
          )}
        </motion.aside>
      )}
    </AnimatePresence>
  );
}
