// The assistant panel's state, outside React: it keeps streaming while the
// panel is closed, and actions, menus and the palette reach it from
// anywhere (the host lives in the app shell).
import { useSyncExternalStore } from "react";
import { queryClient } from "@/app/queryClient";
import { assistantApi, type ConversationView } from "./api";
import { applyLine, itemsOf, type ItemUI } from "./logic";

export interface AssistantState {
  open: boolean;
  conversationId?: string;
  title?: string;
  items: ItemUI[];
  streaming: boolean;
  /** Text waiting in the composer (kept while the panel is closed). */
  draft: string;
  /** Bumped to focus the composer. */
  focus: number;
  /** Folded back into the top bar button (a dot shows); the conversation keeps going. */
  minimized: boolean;
  /** Full height and ui.assistant.expanded_width wide. */
  expanded: boolean;
}

let st: AssistantState = { open: false, items: [], streaming: false, draft: "", focus: 0, minimized: false, expanded: false };
let ctl: AbortController | null = null;
const subs = new Set<() => void>();
const set = (patch: Partial<AssistantState>) => {
  st = { ...st, ...patch };
  subs.forEach((f) => f());
};

export const qks = { list: ["assistant", "conversations"] as const, status: (env?: string, project?: string) => ["assistant", "status", env ?? "", project ?? ""] as const };

export const getAssistant = () => st;

export function useAssistant(): AssistantState {
  return useSyncExternalStore(
    (f) => {
      subs.add(f);
      return () => subs.delete(f);
    },
    () => st,
  );
}

export function openAssistant(prefill?: string) {
  set({ open: true, minimized: false, focus: st.focus + 1, ...(prefill !== undefined ? { draft: prefill } : {}) });
}
export const closeAssistant = () => set({ open: false, minimized: false });
/** A minimized panel comes back rather than closing. */
export const toggleAssistant = () => (st.open && !st.minimized ? closeAssistant() : openAssistant());
export const setMinimized = (minimized: boolean) => set(minimized ? { minimized } : { minimized, focus: st.focus + 1 });
export const toggleExpanded = () => set({ expanded: !st.expanded });
export const setDraft = (draft: string) => set({ draft });

/** Starts an empty conversation (the current one stays in the list). */
export function newConversation() {
  if (st.streaming) stop();
  set({ conversationId: undefined, title: undefined, items: [], open: true, minimized: false, focus: st.focus + 1 });
}

export async function loadConversation(id: string) {
  if (st.streaming) stop();
  set({ conversationId: id, open: true, minimized: false });
  const v = await assistantApi.get(id);
  if (st.conversationId === id) set({ title: v.title, items: itemsOf(v) });
}

/** Stops the model; what it said so far is kept. */
export function stop() {
  ctl?.abort();
  ctl = null;
  set({ streaming: false });
}

/** Called when a conversation was deleted or renamed elsewhere in the panel. */
export function forget(id: string) {
  if (st.conversationId === id) newConversation();
}

export function renamed(v: ConversationView) {
  if (st.conversationId === v.id) set({ title: v.title });
}

/** Sends a message in the current conversation, streaming the answer into the panel. */
export async function send(text: string, where: { environmentId?: string; projectId?: string }) {
  text = text.trim();
  if (!text || st.streaming) return;
  ctl = new AbortController();
  const mine = ctl;
  set({ items: [...st.items, { role: "user", text, tools: [] }], streaming: true, draft: "" });
  try {
    await assistantApi.send({ text, conversationId: st.conversationId, ...where }, (l) => {
      if (ctl !== mine) return;
      if (l.type === "started") return set({ conversationId: l.conversation.id, title: st.title ?? l.conversation.title });
      set({ items: applyLine(st.items, l) });
    }, mine.signal);
  } catch (e) {
    if (ctl === mine) set({ items: applyLine(st.items, { type: "error", text: e instanceof Error ? e.message : String(e), at: new Date().toISOString() }) });
  } finally {
    if (ctl === mine) {
      ctl = null;
      set({ streaming: false });
    }
    void queryClient.invalidateQueries({ queryKey: qks.list });
    void queryClient.invalidateQueries({ queryKey: ["assistant", "status"] });
  }
}
