// The assistant panel's state, outside React: it keeps streaming while the
// panel is closed, and actions, menus and the palette reach it from
// anywhere (the host lives in the app shell).
import { queryOptions } from "@tanstack/react-query";
import { useSyncExternalStore } from "react";
import { qk } from "@/api/queries";
import { ApiError } from "@/api/api";
import type { Environment, EnvironmentView, Project } from "@/api/types";
import { getAppContext } from "@/app/context";
import { envHere } from "@/app/last";
import { queryClient } from "@/app/queryClient";
import { confirmRefused } from "@/peers/signin/again";
import { getSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { toast } from "@/ui/toast";
import { assistantApi, type Attachment, type ConversationView, type StreamLine } from "./api";
import { filesOf, kindOf, shrinkImage, type Draft } from "./attachments";
import { applyLine, itemsOf, pageOf, type ItemUI } from "./logic";
import { appendMentions, liveMentions, relabel, type Here, type Mention } from "./mentions";

export interface AssistantState {
  open: boolean;
  conversationId?: string;
  title?: string;
  items: ItemUI[];
  streaming: boolean;
  /** Text waiting in the composer (kept while the panel is closed). */
  draft: string;
  /** What "@label" in the draft points at. One whose label is no longer in the text stays here and is not sent. */
  mentions: Mention[];
  /** Bumped to focus the composer. */
  focus: number;
  /** That focus puts the caret behind the text. */
  atEnd: boolean;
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
  /** Chats left while they were answering: they go on, and opening one shows the answer as it is written. */
  away: { id: string; title: string }[];
}

/** An answer on its way. The server stores it when it ends and stops it when the request closes, so the request stays open when another chat is opened. */
interface Run {
  ctl: AbortController;
  id?: string;
  title?: string;
  items: ItemUI[];
}

let st: AssistantState = { open: false, items: [], streaming: false, draft: "", mentions: [], focus: 0, atEnd: false, minimized: false, expanded: false, drafts: [], dragging: false, away: [] };
/** The answer of the chat on screen. */
let run: Run | null = null;
const left = new Set<Run>();
const subs = new Set<() => void>();
const set = (patch: Partial<AssistantState>) => {
  st = { ...st, ...patch };
  subs.forEach((f) => f());
};

const showAway = () => set({ away: [...left].flatMap((r) => (r.id ? [{ id: r.id, title: r.title ?? "New chat" }] : [])) });

export const qks = { list: ["assistant", "conversations"] as const, status: (env?: string, project?: string) => ["assistant", "status", env ?? "", project ?? ""] as const };

/** Whether the assistant and coding are on here, and the model. */
export const statusQuery = (w: { environmentId?: string; projectId?: string }) => queryOptions({ queryKey: qks.status(w.environmentId, w.projectId), queryFn: () => assistantApi.status(w), staleTime: 30_000 });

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
  set({ open: true, minimized: false, focus: st.focus + 1, atEnd: prefill !== undefined, ...(prefill !== undefined ? { draft: prefill } : {}) });
}
export const closeAssistant = () => set({ open: false, minimized: false });
/** A minimized panel comes back rather than closing. */
export const toggleAssistant = () => (st.open && !st.minimized ? closeAssistant() : openAssistant());
export const setMinimized = (minimized: boolean) => set(minimized ? { minimized } : { minimized, focus: st.focus + 1 });
/** After opening a page from the panel: a wide panel, or any on a phone, folds into its button instead of covering it. */
export const showPage = () => void ((st.expanded || window.innerWidth < 2 * getSetting("ui.assistant.width")) && st.open && setMinimized(true));
export const toggleExpanded = () => set({ expanded: !st.expanded });
export const setDraft = (draft: string, mentions = st.mentions) => set({ draft, mentions });

const known = () => queryClient.getQueryData<{ projects: Project[]; environments: Environment[] }>(qk.projects);
const here = (): Here => {
  const c = getAppContext();
  return { projectId: c.projectId, environmentId: envHere(c, known()?.environments) };
};

/** Another environment or project was opened: what the draft mentions says where it is from there. */
export function placeDraft() {
  const r = relabel(st.draft, st.mentions, here());
  if (r.text !== st.draft) set({ draft: r.text, mentions: r.mentions });
}

/** m with the names of where it is and its icon, as this browser knows them. */
export function placed(m: Mention): Mention {
  const all = known();
  const env = m.environmentId ? all?.environments.find((e) => e.id === m.environmentId) : undefined;
  const projectId = m.projectId ?? env?.projectId;
  const rows = m.environmentId ? queryClient.getQueryData<EnvironmentView>(qk.env(m.environmentId))?.resources : undefined;
  const self = m.kind === "service" ? rows?.find((r) => r.id === m.id) : undefined;
  return {
    ...m,
    projectId,
    resource: m.resource ?? (m.resourceId ? rows?.find((r) => r.id === m.resourceId)?.name : undefined),
    icon: m.icon ?? (m.kind === "project" ? all?.projects.find((p) => p.id === m.id)?.icon : self?.icon),
    environment: m.environment ?? (m.kind === "environment" ? undefined : env?.name),
    project: m.project ?? (m.kind === "project" ? undefined : all?.projects.find((p) => p.id === projectId)?.name),
  };
}

/** Adds things at the end of the draft and shows the composer with the caret behind them. The chat and the text stay. */
export function mention(...things: Mention[]) {
  const r = appendMentions(st.draft, st.mentions, things.map(placed), here());
  set({ draft: r.text, mentions: r.mentions, open: true, minimized: false, focus: st.focus + 1, atEnd: true });
}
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

/** Takes the chat off the screen; an answer on its way goes on. */
function leave() {
  if (!run) return;
  run.title = st.title;
  left.add(run);
  run = null;
  set({ streaming: false });
  showAway();
}

/** Starts an empty conversation (the current one stays in the list, still answering if it was). */
export function newConversation() {
  leave();
  set({ conversationId: undefined, title: undefined, items: [], open: true, minimized: false, focus: st.focus + 1, lookingAt: undefined });
}

/** Points the assistant at something ("deployment dep_1 of api (failed)"), or clears it. */
export const setLookingAt = (lookingAt?: string) => set({ lookingAt });

/**
 * Opens a new conversation about one thing and sends the question at once
 * (Diagnose on a failed deployment, D162): a click there is the request.
 * `file` goes along with it: what a machine printed is data for the model,
 * which a message of the person's is not.
 */
export async function askAssistant(text: string, lookingAt: string, where: { environmentId?: string; projectId?: string }, file?: File) {
  newConversation();
  set({ lookingAt });
  let sent: Attachment[] = [];
  if (file) {
    try {
      sent = [await assistantApi.upload(file, () => {}, new AbortController().signal)];
    } catch (e) {
      toast({ title: "Asked without the outputs", description: `They could not be attached: ${errText(e)}`, tone: "danger" });
    }
    if (st.lookingAt !== lookingAt || st.items.length) return; // another chat was opened meanwhile
  }
  void send(text, where, sent);
}

export async function loadConversation(id: string) {
  leave();
  const back = [...left].find((r) => r.id === id);
  if (back) {
    left.delete(back);
    run = back;
    set({ conversationId: id, title: back.title, items: back.items, streaming: true, open: true, minimized: false });
    return showAway();
  }
  set({ conversationId: id, open: true, minimized: false });
  const v = await assistantApi.get(id);
  if (st.conversationId === id) set({ title: v.title, items: itemsOf(v) });
}

/** What the server reads of a mention; the rest it writes itself. */
const wire = ({ kind, label, id, projectId, environmentId, resourceId, query, range, summary, name }: Mention): Mention => ({ kind, label, id, projectId, environmentId, resourceId, query, range, summary, name });

/** Stops the model; what it said so far is kept. */
export function stop() {
  run?.ctl.abort();
  run = null;
  const last = st.items[st.items.length - 1];
  const empty = last?.role === "assistant" && !last.text && !last.tools.length && !last.error;
  set({ streaming: false, ...(empty ? { items: st.items.slice(0, -1) } : {}) });
}

/** Called when a conversation was deleted or renamed elsewhere in the panel. */
export function forget(id: string) {
  for (const r of left) if (r.id === id) r.ctl.abort();
  if (st.conversationId !== id) return;
  if (st.streaming) stop();
  newConversation();
}

export function renamed(v: ConversationView) {
  if (st.conversationId === v.id) set({ title: v.title });
}

/**
 * Sends a message in the current conversation, streaming the answer into the
 * panel. Without `again` it takes the composer's uploaded files and mentions
 * (and clears them with its text); `again` re-sends an earlier message's files
 * and `mentions`, and leaves the composer alone.
 */
export async function send(text: string, where: { environmentId?: string; projectId?: string }, again?: Attachment[], mentions?: Mention[]) {
  text = text.trim();
  const fromComposer = !again;
  const named = mentions ?? (fromComposer ? liveMentions(text, st.mentions) : []);
  const attachments = again ?? st.drafts.flatMap((d) => (d.status === "ready" && d.att ? [d.att] : []));
  if ((!text && !attachments.length) || st.streaming) return;
  const mine: Run = { ctl: new AbortController(), id: st.conversationId, title: st.title, items: [] };
  if (fromComposer) st.drafts.forEach((d) => d.preview && URL.revokeObjectURL(d.preview));
  const user: ItemUI = { role: "user", text, tools: [], ...(attachments.length ? { attachments } : {}), ...(named.length ? { mentions: named } : {}) };
  // The empty answer shows "Thinking" at once: a model may think or write a tool call for a while before anything streams.
  set({ items: [...st.items, user, { role: "assistant", text: "", tools: [] }], streaming: true, ...(fromComposer ? { drafts: [], draft: "", mentions: [] } : {}) });
  mine.items = st.items;
  run = mine;
  // Into the chat on screen, or kept with a chat that was left.
  const show = (l: StreamLine) => {
    mine.items = applyLine(mine.items, l);
    if (run !== mine) return;
    set({ items: mine.items });
    if (l.type === "tool_result") confirmRefused(l.result);
  };
  try {
    const ids = attachments.map((a) => a.id);
    const page = pageOf(document.title, window.location.pathname);
    const body = { text, conversationId: st.conversationId, ...where, page, ...(st.lookingAt ? { selection: st.lookingAt } : {}), ...(ids.length ? { attachments: ids } : {}), ...(named.length ? { mentions: named.map(wire) } : {}) };
    await assistantApi.send(body, (l) => {
      if (l.type !== "started") return show(l);
      mine.id = l.conversation.id;
      mine.title ??= l.conversation.title;
      if (run === mine) set({ conversationId: mine.id, title: st.title ?? mine.title });
      else showAway();
    }, mine.ctl.signal);
  } catch (e) {
    show({ type: "error", text: e instanceof Error ? e.message : String(e), at: new Date().toISOString() });
    // Refused before the server took it (too many mentions, for one): it is there again to change.
    if (e instanceof ApiError && fromComposer && run === mine && !st.draft) set({ draft: text, mentions: named });
  } finally {
    if (run === mine) {
      run = null;
      set({ streaming: false });
    } else if (left.delete(mine)) showAway();
    void queryClient.invalidateQueries({ queryKey: qks.list });
    void queryClient.invalidateQueries({ queryKey: ["assistant", "status"] });
  }
}
