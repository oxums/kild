// The assistant panel (docs/10 "Assistant", D106), shaped like Linear's
// agent panel: a card that drops down from the top bar's agent button over any
// screen (it never blocks the canvas); plus starts a new chat, expand makes it
// full height, and Minimize (chat options) folds it back into the button.
// Replies stream in as plain text with Copy / Answer again / Reply under
// them; each tool call is one compact chip that expands to its input and
// result. The assistant can stage changes but never apply them, which the
// empty state says and the server enforces; when it staged something, a
// callout opens the review. Context menus on messages, chips and the header
// carry the primary actions, which are also buttons. Springs from ui.motion.*.
// Files dropped anywhere on the panel attach to the message (a dashed drop
// zone shows while they are dragged over it, NN/g "Drag–and–Drop").
import { useQuery } from "@tanstack/react-query";
import { Code2, Copy, Crosshair, FileStack, History, Maximize2, MessageSquarePlus, Minimize2, Minus, MoreHorizontal, Paperclip, Pencil, Pin, PinOff, Plug, Plus, Reply, RotateCcw, Trash2, X } from "lucide-react";
import { AnimatePresence, motion, useDragControls, useMotionValue, type Transition } from "motion/react";
import { useEffect, useRef, useState, useSyncExternalStore, type DragEvent } from "react";
import { runAction } from "@/actions/registry";
import { envQuery, useProjects } from "@/api/queries";
import { useAppContext } from "@/app/context";
import { envHere } from "@/app/last";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/sandboxes/actions";
import { requestAddProvider } from "@/settings/ai/add-request";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { assistantApi, type Attachment, type ConversationView } from "./api";
import { SentFiles } from "./AttachmentChips";
import { ASSISTANT_BUTTON_ID } from "./AssistantButton";
import { Composer } from "./Composer";
import { ASSISTANT_OFF, changedDraft, suggestionsOf, usageText, type ItemUI } from "./logic";
import { Markdown } from "./Markdown";
import type { Mention } from "./mentions";
import { MentionText } from "./MentionText";
import { Thinking } from "./Thinking";
import { ToolStack } from "./ToolChip";
import { attachFiles, closeAssistant, forget, loadConversation, newConversation, openAssistant, qks, renamed, send, setDragging, setLookingAt, setMinimized, showPage, statusQuery, toggleExpanded, useAssistant } from "./store";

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

/** Other conversations, newest first, each with its own actions; before them the ones still answering. */
function recentEntries(list: ConversationView[], away: { id: string; title: string }[], current?: string): MenuEntry[] {
  const busy: MenuEntry[] = away.map((v) => ({ kind: "item", label: `Answering: ${v.title}`, onSelect: () => void loadConversation(v.id) }));
  const rest: MenuEntry[] = list.filter((v) => !away.some((a) => a.id === v.id)).slice(0, 30).map((v) => ({
    kind: "submenu",
    label: (v.pinned ? "📌 " : "") + v.title,
    items: [
      { kind: "item", label: "Open", checked: v.id === current, onSelect: () => void loadConversation(v.id) },
      v.pinned ? { kind: "item", label: "Unpin", icon: PinOff, onSelect: () => void pin(v, false) } : { kind: "item", label: "Pin", icon: Pin, onSelect: () => void pin(v, true) },
      { kind: "separator" },
      { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void deleteConversation(v) },
    ],
  }));
  const out = [...busy, ...rest];
  return out.length ? out : [{ kind: "label", label: "No chats yet" }];
}

/** "Today 21:03", "Yesterday 09:12", or "Mon 14 Dec 21:03". */
function when(iso: string | undefined, now = new Date()): string {
  const d = iso ? new Date(iso) : now;
  const time = d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
  const day = (x: Date) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime();
  const diff = Math.round((day(now) - day(d)) / 86_400_000);
  if (diff === 0) return `Today ${time}`;
  if (diff === 1) return `Yesterday ${time}`;
  return `${d.toLocaleDateString(undefined, { weekday: "short", day: "numeric", month: "short" })} ${time}`;
}

/** The panel's own spring (ui.assistant.motion.*): quicker and bouncier than the shared "gentle" one. */
function usePanelSpring(reduce: boolean): Transition {
  const duration = useSetting("ui.assistant.motion.duration");
  const bounce = useSetting("ui.assistant.motion.bounce");
  const speed = useSetting("ui.motion.speed");
  return reduce ? { type: "tween", duration: 0.15 / speed, ease: "easeOut" } : { type: "spring", duration: duration / speed, bounce };
}

/**
 * Where the top bar's agent button is, and the window's size, live ("left,bottom,vw,vh"
 * as a string so the snapshot is stable): the panel drops down from the button.
 */
function useAnchor(): { left: number; top: number; vw: number; vh: number; cx: number; cy: number } {
  const snap = useSyncExternalStore(
    (f) => (window.addEventListener("resize", f), () => window.removeEventListener("resize", f)),
    () => {
      const r = document.getElementById(ASSISTANT_BUTTON_ID)?.getBoundingClientRect();
      return `${r?.left ?? window.innerWidth},${r?.bottom ?? 48},${window.innerWidth},${window.innerHeight},${r ? r.left + r.width / 2 : window.innerWidth},${r ? r.top + r.height / 2 : 24}`;
    },
  );
  const [left, top, vw, vh, cx, cy] = snap.split(",").map(Number) as [number, number, number, number, number, number];
  return { left, top, vw, vh, cx, cy };
}

function Message({ it, prev, last, streaming, onRetry, onQuote }: { it: ItemUI; prev?: ItemUI; last: boolean; streaming: boolean; onRetry(text: string, files?: Attachment[], mentions?: Mention[]): void; onQuote(text: string): void }) {
  const spring = useSpring("bouncy");
  const where = useWhere();
  const ask = prev?.role === "user" ? prev.text : "";
  const askFiles = prev?.role === "user" ? prev.attachments : undefined;
  const askMentions = prev?.role === "user" ? prev.mentions : undefined;
  const entries = (): MenuEntry[] => [
    { kind: "item", label: "Copy text", icon: Copy, disabled: it.text ? false : "Nothing to copy", onSelect: () => copy(it.text, "Text") },
    { kind: "item", label: "Reply to this", icon: Reply, disabled: it.text ? false : "Nothing to quote", onSelect: () => onQuote(it.text) },
    it.role === "user"
      ? { kind: "item", label: "Ask again", icon: RotateCcw, disabled: streaming ? "Wait for the answer" : false, onSelect: () => onRetry(it.text, it.attachments, it.mentions) }
      : { kind: "item", label: "Answer again", icon: RotateCcw, disabled: streaming ? "Wait for the answer" : ask || askFiles?.length ? false : "No question to ask again", onSelect: () => onRetry(ask, askFiles, askMentions) },
  ];
  const menu = useContextMenu(entries);
  if (it.role === "user") {
    return (
      <motion.div initial={{ opacity: 0, y: 8, scale: 0.98 }} animate={{ opacity: 1, y: 0, scale: 1 }} transition={spring} style={{ originX: 1 }} className="flex flex-col items-end gap-1.5" onContextMenu={menu}>
        {!!it.attachments?.length && <SentFiles files={it.attachments} />}
        {it.text && <div className="max-w-[85%] rounded-[12px] bg-surface-3 px-3 py-2 whitespace-pre-wrap wrap-anywhere text-fg"><MentionText text={it.text} mentions={it.mentions} /></div>}
      </motion.div>
    );
  }
  const busy = last && streaming;
  return (
    <motion.div initial={{ opacity: 0, y: 6 }} animate={{ opacity: 1, y: 0 }} transition={spring} className="group/msg space-y-2" onContextMenu={menu}>
      {it.tools.length > 0 && <ToolStack tools={it.tools} done={!busy} tookMs={it.tookMs} where={where} />}
      {it.text && (
        <div className="leading-[1.6] text-fg">
          <Markdown text={it.text} streaming={busy} />
        </div>
      )}
      {/* The whole answer long (as tall as the action row that replaces it), so its shimmer never restarts and tool calls show on it. */}
      {busy && <Thinking tools={it.tools} />}
      {it.error &&
        (it.errorCode === "no_provider" ? (
          <div role="alert" className="flex items-center gap-2 rounded-[10px] border border-line bg-tint/[0.04] py-1.5 pr-1.5 pl-2.5 text-[12px] text-fg">
            <span className="flex-1">You must add a provider first</span>
            <Button size="xs" variant="primary" icon={Plus} onClick={() => {
                requestAddProvider();
                void router.navigate({ to: "/settings", search: { section: "AI" } });
              }}>
              Add provider
            </Button>
          </div>
        ) : (
          <div role="alert" className="rounded-[10px] border border-crashed/30 bg-crashed/[0.08] px-2.5 py-1.5 text-[12px] text-crashed">
            {it.error}
          </div>
        ))}
      {/* Always the same height once the reply is done, so nothing below moves. */}
      {!busy && it.text && (
        <motion.div initial={{ opacity: 0 }} animate={{ opacity: 1 }} transition={spring} className="-ml-1.5 flex gap-0.5 text-fg-subtle [&_button]:size-7 [&_svg]:size-[14px]">
          <IconButton label="Copy" icon={Copy} size="icon-sm" onClick={() => copy(it.text, "Text")} />
          <IconButton label="Answer again" icon={RotateCcw} size="icon-sm" disabled={(!ask && !askFiles?.length) || streaming} onClick={() => onRetry(ask, askFiles, askMentions)} />
          <IconButton label="Reply to this" icon={Reply} size="icon-sm" onClick={() => onQuote(it.text)} />
          {it.model && (
            <button
              type="button"
              title={["The model that answered. Click to copy its id.", usageText(it.usage) && `Tokens: ${usageText(it.usage)}`].filter(Boolean).join("\n")}
              onClick={() => copy(it.model ?? "", "Model id")}
              className="ml-auto h-5! w-auto! max-w-48 truncate self-center rounded-full px-2 font-mono text-[11px] leading-5 text-fg-subtle transition-[color,background-color] duration-150 hover:bg-tint/[0.06] hover:text-fg-muted"
            >
              {it.model}
            </button>
          )}
        </motion.div>
      )}
    </motion.div>
  );
}

export function AssistantPanel() {
  const s = useAssistant();
  const c = useAppContext();
  const w = useWhere();
  const projects = useProjects().data;
  const width = useSetting("ui.assistant.width");
  const height = useSetting("ui.assistant.height");
  const wide = useSetting("ui.assistant.expanded_width");
  const suggestions = suggestionsOf(useSetting("ui.assistant.suggestions"));
  const reduce = useReduce();
  const pop = usePanelSpring(reduce);
  const openScale = useSetting("ui.motion.app_open_scale");
  const speed = useSetting("ui.motion.speed");
  const anchor = useAnchor();
  const status = useQuery({ ...statusQuery(w), enabled: s.open });
  const list = useQuery({ queryKey: qks.list, queryFn: () => assistantApi.list(), staleTime: 30_000, enabled: s.open });
  const scroller = useRef<HTMLDivElement>(null);
  const stick = useRef(true);
  const [renaming, setRenaming] = useState(false);
  const [started] = useState(() => new Date().toISOString());
  // Your draft, live over the socket: the "staged" callout goes once it is deployed or discarded.
  const staged = useQuery({ ...envQuery(c.envId ?? ""), enabled: !!c.envId, select: (v) => v.changeset?.changes.length ?? 0 }).data;
  // Dragged by the header; back under the agent button when it opens again or changes size.
  const drag = useDragControls();
  const x = useMotionValue(0);
  const y = useMotionValue(0);
  useEffect(() => {
    x.set(0);
    y.set(0);
    // oxlint-disable-next-line react/exhaustive-effect-dependencies -- reset on open and on expand
  }, [s.open, s.expanded, x, y]);

  useEffect(() => {
    const el = scroller.current;
    if (el && stick.current) el.scrollTo({ top: el.scrollHeight });
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- follow the conversation as it grows
  }, [s.items]);

  const problem = status.data?.problem || (status.data && !status.data.assistant ? ASSISTANT_OFF : "");
  const model = status.data?.models?.find((m) => m.id === status.data?.model);
  const hasFiles = (e: DragEvent) => e.dataTransfer.types.includes("Files");
  const disabled: string | false = problem ? "Set up a model provider first" : false;
  const current = list.data?.find((v) => v.id === s.conversationId);
  const lastUser = [...s.items].reverse().find((i) => i.role === "user");
  const title = s.title ?? "New chat";
  // Just under the agent button, its left edge on the button's (kept 12px inside the window).
  const top = anchor.top + 8;
  const room = Math.max(320, anchor.vh - top - 12);
  const size = s.expanded ? { width: Math.min(wide, anchor.vw - 24), height: room } : { width: Math.min(width, anchor.vw - 24), height: Math.min(height, room) };
  const left = Math.max(12, Math.min(anchor.left, anchor.vw - size.width - 12));

  const envId = envHere(c, projects?.environments);
  const noCoding = !envId ? "Open a project first" : status.data && !status.data.coding ? "Coding tasks are turned off here. Turn on coding.enabled in Settings → Coding." : false;
  const openCoding = () => {
    if (noCoding || !c.projectId || !envId) return;
    void router.navigate({ to: "/p/$projectId/e/$envId/coding", params: { projectId: c.projectId, envId } });
    showPage();
  };
  const headerEntries = (): MenuEntry[] => [
    { kind: "item", label: "New chat", icon: MessageSquarePlus, onSelect: newConversation },
    { kind: "item", label: "Coding tasks", icon: Code2, disabled: noCoding, onSelect: openCoding },
    { kind: "item", label: "Rename…", icon: Pencil, disabled: s.conversationId ? false : "Send a message first", onSelect: () => setRenaming(true) },
    ...(current ? [current.pinned ? { kind: "item" as const, label: "Unpin", icon: PinOff, onSelect: () => void pin(current, false) } : { kind: "item" as const, label: "Pin", icon: Pin, onSelect: () => void pin(current, true) }] : []),
    { kind: "submenu", label: "Recent chats", icon: History, items: recentEntries(list.data ?? [], s.away, s.conversationId) },
    { kind: "item", label: "Use Kild from your own agent…", icon: Plug, onSelect: () => void router.navigate({ to: "/settings/mcp" }) },
    { kind: "item", label: "Minimize", icon: Minus, onSelect: () => setMinimized(true) },
    { kind: "separator" },
    { kind: "item", label: "Delete chat…", icon: Trash2, danger: true, disabled: s.conversationId ? false : "Nothing to delete", onSelect: () => void deleteConversation({ id: s.conversationId!, title }) },
  ];
  const headerMenu = useContextMenu(headerEntries);

  const saveTitle = async (next: string) => {
    setRenaming(false);
    if (!s.conversationId || !next.trim() || next === s.title) return;
    try {
      renamed(await assistantApi.update(s.conversationId, { title: next.trim() }));
      void queryClient.invalidateQueries({ queryKey: qks.list });
    } catch (e) {
      toast({ title: "Couldn't rename it", description: errText(e), tone: "danger" });
    }
  };
  const quote = (text: string) => {
    const q = text.trim().split("\n").slice(0, 6).map((l) => `> ${l}`).join("\n");
    openAssistant(`${q}\n\n${s.draft}`);
  };

  return (
    <AnimatePresence>
      {s.open && !s.minimized && (
        <motion.aside
          key="assistant"
          // Grows out of the agent button's centre and shrinks back into it, like a macOS app opening.
          initial={{ opacity: 0, scale: reduce ? 1 : openScale, filter: reduce ? "blur(0px)" : "blur(6px)", ...size }}
          animate={{ opacity: 1, scale: 1, filter: "blur(0px)", ...size }}
          exit={{ opacity: 0, scale: reduce ? 1 : openScale, filter: reduce ? "blur(0px)" : "blur(4px)", transition: { duration: (reduce ? 0.1 : 0.2) / speed, ease: [0.4, 0, 1, 1] } }}
          transition={pop}
          drag
          dragListener={false}
          dragControls={drag}
          dragMomentum={false}
          dragElastic={0.08}
          dragConstraints={{ left: 12 - left, right: anchor.vw - 12 - size.width - left, top: 12 - top, bottom: anchor.vh - 12 - size.height - top }}
          style={{ x, y, top, left, transformOrigin: `${anchor.cx - left}px ${anchor.cy - top}px` }}
          onKeyDown={(e) => e.key === "Escape" && !e.defaultPrevented && closeAssistant()}
          onDragEnter={(e) => hasFiles(e) && !problem && setDragging(true)}
          onDragOver={(e) => {
            if (!hasFiles(e) || problem) return;
            e.preventDefault();
            e.dataTransfer.dropEffect = "copy";
            setDragging(true);
          }}
          onDragLeave={(e) => !e.currentTarget.contains(e.relatedTarget as Node | null) && setDragging(false)}
          onDrop={(e) => {
            setDragging(false);
            if (!hasFiles(e) || problem) return;
            e.preventDefault();
            attachFiles(e.dataTransfer.files);
          }}
          aria-label="Assistant"
          className="fixed z-40 flex flex-col overflow-hidden rounded-[16px] bg-surface text-[13px] shadow-float"
        >
          <AnimatePresence>
            {s.dragging && (
              <motion.div
                key="drop"
                initial={{ opacity: 0, scale: reduce ? 1 : 0.97 }}
                animate={{ opacity: 1, scale: 1 }}
                exit={{ opacity: 0, scale: reduce ? 1 : 0.98, transition: { duration: 0.12 } }}
                transition={pop}
                // Under the pointer the whole time it is over the panel; events pass through to the panel.
                className="pointer-events-none absolute inset-1.5 z-20 grid place-items-center rounded-[13px] border-2 border-dashed border-accent/60 bg-surface/85 backdrop-blur-sm"
              >
                <div className="flex flex-col items-center gap-1.5 text-center">
                  <motion.span initial={{ y: reduce ? 0 : 6 }} animate={{ y: 0 }} transition={pop} className="grid size-10 place-items-center rounded-full bg-accent/[0.12] text-accent">
                    <Paperclip size={18} aria-hidden />
                  </motion.span>
                  <span className="text-[13.5px] font-semibold text-fg">Drop to attach</span>
                  <span className="text-[12px] text-fg-subtle">Images, PDFs, Word and text files</span>
                </div>
              </motion.div>
            )}
          </AnimatePresence>
          <header
            className="flex h-12 shrink-0 cursor-grab touch-none items-center gap-1 pr-2 pl-4 active:cursor-grabbing"
            onContextMenu={headerMenu}
            onPointerDown={(e) => !(e.target as HTMLElement).closest("button,input") && drag.start(e)}
          >
            {renaming ? (
              <input
                autoFocus
                defaultValue={s.title}
                aria-label="Chat title"
                onBlur={(e) => void saveTitle(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") void saveTitle(e.currentTarget.value);
                  if (e.key === "Escape") {
                    e.preventDefault();
                    setRenaming(false);
                  }
                }}
                className="k-ring min-w-0 flex-1 rounded-xs bg-surface-2 px-1.5 py-0.5 text-[14px] font-semibold text-fg outline-none"
              />
            ) : (
              <span
                className="min-w-0 truncate text-[14px] font-semibold text-fg"
                onDoubleClick={() => s.conversationId && setRenaming(true)}
                title={s.conversationId ? "Double-click to rename" : undefined}
              >
                {title}
              </span>
            )}
            {!renaming && <DropdownMenu entries={headerEntries()} trigger={<IconButton label="Chat options" icon={MoreHorizontal} size="icon-sm" />} />}
            <div className="flex-1" />
            {/* aria-disabled: a disabled button would not show why */}
            <IconButton label={!envId ? `Coding tasks: ${noCoding}` : noCoding || "Coding tasks"} icon={Code2} size="icon-sm" aria-disabled={!!noCoding || undefined} onClick={openCoding} className="aria-disabled:cursor-not-allowed aria-disabled:opacity-45" />
            <IconButton label="New chat" icon={Plus} size="icon-sm" onClick={newConversation} />
            <IconButton label={s.expanded ? "Shrink" : "Expand"} icon={s.expanded ? Minimize2 : Maximize2} size="icon-sm" onClick={toggleExpanded} />
            <IconButton label="Close" shortcut={["mod", "j"]} icon={X} size="icon-sm" onClick={closeAssistant} />
          </header>

          <div
            ref={scroller}
            onScroll={(e) => {
              const el = e.currentTarget;
              stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
            }}
            className="min-h-0 flex-1 space-y-5 overflow-y-auto px-4 pt-1 pb-4"
          >
            {problem && (
              <div role="alert" className="rounded-[10px] border border-warning/30 bg-warning/[0.08] px-3 py-2 text-[12.5px] text-fg">
                {problem}
              </div>
            )}
            {s.items.length === 0 && !problem && (
              <div className="flex min-h-full flex-col justify-end gap-3 pb-1">
                <div className="flex flex-col gap-1">
                  {suggestions.map((q, i) => (
                    <motion.button
                      key={q}
                      type="button"
                      initial={{ opacity: 0, y: 6 }}
                      animate={{ opacity: 1, y: 0 }}
                      transition={{ ...pop, delay: i * 0.03 }}
                      onClick={() => void send(q, w, [])}
                      className="k-ring rounded-[10px] px-3 py-2 text-left text-fg-muted transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.05] hover:text-fg active:scale-[0.98]"
                    >
                      {q}
                    </motion.button>
                  ))}
                </div>
              </div>
            )}
            {s.items.length > 0 && <div className="pt-1 text-center text-[12px] text-fg-subtle">{when(current?.createdAt ?? started)}</div>}
            {s.items.map((it, i) => (
              <Message
                key={i}
                it={it}
                prev={s.items[i - 1]}
                last={i === s.items.length - 1}
                streaming={s.streaming}
                onRetry={(text, files, mentions) => void send(text, w, files ?? [], mentions)}
                onQuote={quote}
              />
            ))}
          </div>

          <AnimatePresence>
            {!s.streaming && changedDraft(s.items) && (staged ?? 1) > 0 && (
              <motion.div
                initial={{ opacity: 0, y: 12, scale: 0.97 }}
                animate={{ opacity: 1, y: 0, scale: 1 }}
                exit={{ opacity: 0, y: 8, scale: 0.98 }}
                transition={pop}
                className="mx-2.5 mb-2 flex items-center gap-2 rounded-[12px] border border-staged/40 bg-staged/[0.08] px-3 py-2"
              >
                <FileStack size={14} className="shrink-0 text-staged" aria-hidden />
                <span className="flex-1 text-[12.5px] text-fg">Changes are staged in your draft.</span>
                <Button size="xs" variant="primary" onClick={() => reviewChanges(c.projectId, c.envId)}>
                  Review
                </Button>
              </motion.div>
            )}
          </AnimatePresence>

          {lastUser && !s.streaming && s.items[s.items.length - 1]?.error && (
            <div className="px-3 pb-1.5">
              <Button size="xs" variant="ghost" icon={RotateCcw} onClick={() => send(lastUser.text, w, lastUser.attachments ?? [], lastUser.mentions)}>
                Try again
              </Button>
            </div>
          )}
          <AnimatePresence initial={false}>
            {s.lookingAt && (
              // What the assistant was pointed at (Diagnose...): sent as context with each message until removed.
              <motion.div key="looking" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={pop} className="overflow-hidden px-3">
                <div className="mb-1.5 flex w-fit max-w-full items-center gap-1.5 rounded-full border border-line bg-tint/[0.04] py-0.5 pr-0.5 pl-2 text-[11.5px] text-fg-muted">
                  <Crosshair size={11} aria-hidden className="shrink-0" />
                  <span className="min-w-0 truncate" title={s.lookingAt}>
                    Looking at {s.lookingAt}
                  </span>
                  <IconButton label="Stop sending this as context" icon={X} size="icon-sm" className="size-5! [&_svg]:size-3!" onClick={() => setLookingAt(undefined)} />
                </div>
              </motion.div>
            )}
          </AnimatePresence>
          <Composer disabled={disabled} where={w} here={{ projectId: w.projectId, environmentId: envId }} model={model?.id ?? status.data?.model} inputs={model?.inputs} />
        </motion.aside>
      )}
    </AnimatePresence>
  );
}
