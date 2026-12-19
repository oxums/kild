// The assistant panel's state, outside React: it keeps streaming while the
// panel is closed, and actions, menus and the palette reach it from
// anywhere (the host lives in the app shell).
import { useSyncExternalStore } from "react";
import { queryClient } from "@/app/queryClient";
import { getSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { assistantApi, type Attachment, type ConversationView } from "./api";
import { filesOf, kindOf, shrinkImage, type Draft } from "./attachments";
import { applyLine, itemsOf, pageOf, type ItemUI } from "./logic";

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
  /** Files waiting in the composer, uploading or uploaded. */
  drafts: Draft[];
  /** A file is dragged over the panel. */
  dragging: boolean;
  /** What the user pointed the assistant at (a failed deployment...), sent with each message as context until removed. */
  lookingAt?: string;
}

let st: AssistantState = { open: false, items: [], streaming: false, draft: "", focus: 0, minimized: false, expanded: false, drafts: [], dragging: false };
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
export const setDragging = (dragging: boolean) => st.dragging !== dragging && set({ dragging });

const uploads = new Map<string, AbortController>();
const patchDraft = (key: string, patch: Partial<Draft>) => set({ drafts: st.drafts.map((d) => (d.key === key ? { ...d, ...patch } : d)) });

/**
 * Adds files to the message: each gets a chip at once and uploads in the
 * background (images scaled down first, ui.assistant.attachments.*).
 */
export function attachFiles(list: FileList | readonly File[] | null | undefined) {
  const files = filesOf(list);
  if (!files.length) return;
  const added: Draft[] = files.map((f) => ({
    key: crypto.randomUUID(),
    name: f.name,
    size: f.size,
    kind: kindOf(f.name),
    status: "uploading",
    progress: 0,
    preview: kindOf(f.name) === "image" ? URL.createObjectURL(f) : undefined,
  }));
  set({ drafts: [...st.drafts, ...added], open: true, minimized: false, focus: st.focus + 1 });
  added.forEach((d, i) => void upload(d.key, files[i]!));
}

async function upload(key: string, file: File) {
  const ctl = new AbortController();
  uploads.set(key, ctl);
  try {
    const body = kindOf(file.name) === "image" ? await shrinkImage(file, getSetting("ui.assistant.attachments.image_max_px"), getSetting("ui.assistant.attachments.image_quality")) : file;
    const att = await assistantApi.upload(body, (progress) => patchDraft(key, { progress }), ctl.signal);
    if (!st.drafts.some((d) => d.key === key)) return void assistantApi.removeAttachment(att.id).catch(() => {}); // removed while uploading
    patchDraft(key, { status: "ready", progress: 1, att, kind: att.kind, size: att.size });
  } catch (e) {
    if ((e as Error).name === "AbortError") return;
    patchDraft(key, { status: "error", error: errText(e) });
  } finally {
    uploads.delete(key);
  }
}

/** Removes a chip: stops its upload, or deletes the uploaded file. */
export function removeDraft(key: string) {
  const d = st.drafts.find((x) => x.key === key);
  if (!d) return;
  uploads.get(key)?.abort();
  if (d.preview) URL.revokeObjectURL(d.preview);
  if (d.att) void assistantApi.removeAttachment(d.att.id).catch(() => {});
  set({ drafts: st.drafts.filter((x) => x.key !== key) });
}

/** Starts an empty conversation (the current one stays in the list). */
export function newConversation() {
  if (st.streaming) stop();
  set({ conversationId: undefined, title: undefined, items: [], open: true, minimized: false, focus: st.focus + 1, lookingAt: undefined });
}

/** Points the assistant at something ("deployment dep_1 of api (failed)"), or clears it. */
export const setLookingAt = (lookingAt?: string) => set({ lookingAt });

/**
 * Opens a new conversation about one thing and sends the question at once
 * (Diagnose on a failed deployment, D162): a click there is the request.
 */
export function askAssistant(text: string, lookingAt: string, where: { environmentId?: string; projectId?: string }) {
  newConversation();
  set({ lookingAt });
  void send(text, where, []);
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
  const last = st.items[st.items.length - 1];
  const empty = last?.role === "assistant" && !last.text && !last.tools.length && !last.error;
  set({ streaming: false, ...(empty ? { items: st.items.slice(0, -1) } : {}) });
}

/** Called when a conversation was deleted or renamed elsewhere in the panel. */
export function forget(id: string) {
  if (st.conversationId === id) newConversation();
}

export function renamed(v: ConversationView) {
  if (st.conversationId === v.id) set({ title: v.title });
}

/**
 * Sends a message in the current conversation, streaming the answer into the
 * panel. Without `again` it takes the composer's uploaded files (and clears
 * them); `again` re-sends an earlier message's files.
 */
export async function send(text: string, where: { environmentId?: string; projectId?: string }, again?: Attachment[]) {
  text = text.trim();
  const fromComposer = !again;
  const attachments = again ?? st.drafts.flatMap((d) => (d.status === "ready" && d.att ? [d.att] : []));
  if ((!text && !attachments.length) || st.streaming) return;
  ctl = new AbortController();
  const mine = ctl;
  if (fromComposer) st.drafts.forEach((d) => d.preview && URL.revokeObjectURL(d.preview));
  const user: ItemUI = { role: "user", text, tools: [], ...(attachments.length ? { attachments } : {}) };
  // The empty answer shows "Thinking" at once: a model may think or write a tool call for a while before anything streams.
  set({ items: [...st.items, user, { role: "assistant", text: "", tools: [] }], streaming: true, draft: "", ...(fromComposer ? { drafts: [] } : {}) });
  try {
    const ids = attachments.map((a) => a.id);
    const page = pageOf(document.title, window.location.pathname);
    const body = { text, conversationId: st.conversationId, ...where, page, ...(st.lookingAt ? { selection: st.lookingAt } : {}), ...(ids.length ? { attachments: ids } : {}) };
    await assistantApi.send(body, (l) => {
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
