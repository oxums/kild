// The Kild Agent tab's page: a chat about this function. Ideas from Kilo
// Code's VS Code chat (github.com/Kilo-Org/kilocode, packages/kilo-vscode:
// WelcomeEmptyState, VscodeUserMessage, CodeContextChips, PromptInput,
// RevertBanner): a welcome state with suggestions and recent conversations,
// user bubbles and full-width answers, context chips above the composer, Enter
// to send with Up/Down recalling sent prompts at the text's edges, and a
// changed-files card with +/- counts, Review and Undo. Rows render by key, so a
// new row springs in once and nothing already on screen re-animates or moves.
// Theme variables only (light, dark and high contrast).
import type { AgentContext } from "../logic";
import type { AgentItem, FromPanel, PanelState, ToPanel } from "../protocol";
import { esc, md } from "./md";

type Vsc = { postMessage(m: FromPanel): void; getState(): unknown; setState(s: unknown): void };
type Draft = { text: string; chips: AgentContext[]; sent: string[] };

const label = (c: AgentContext) => `${c.path.split("/").pop()}${c.start ? `:${c.start}${c.end && c.end !== c.start ? `-${c.end}` : ""}` : ""}`;
const glyph = {
  spark: `<svg viewBox="0 0 24 24" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linejoin="round"><path d="M12 3l1.9 5.1L19 10l-5.1 1.9L12 17l-1.9-5.1L5 10l5.1-1.9z"/><path d="M19 15l.7 1.8 1.8.7-1.8.7L19 20l-.7-1.8-1.8-.7 1.8-.7z"/></svg>`,
  send: `<svg viewBox="0 0 16 16" aria-hidden="true"><path fill="currentColor" d="M8 2.5a.75.75 0 0 1 .53.22l4 4a.75.75 0 1 1-1.06 1.06L8.75 5.06v7.69a.75.75 0 0 1-1.5 0V5.06L4.53 7.78a.75.75 0 0 1-1.06-1.06l4-4A.75.75 0 0 1 8 2.5z"/></svg>`,
  plus: `<svg viewBox="0 0 16 16" aria-hidden="true"><path fill="currentColor" d="M8 2.75a.75.75 0 0 1 .75.75v3.75h3.75a.75.75 0 0 1 0 1.5H8.75v3.75a.75.75 0 0 1-1.5 0V8.75H3.5a.75.75 0 0 1 0-1.5h3.75V3.5A.75.75 0 0 1 8 2.75z"/></svg>`,
  history: `<svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="1.3" stroke-linecap="round"><path d="M2.6 8a5.4 5.4 0 1 0 1.6-3.8"/><path d="M2.4 2.6v2.6H5"/><path d="M8 5.2V8l1.9 1.3"/></svg>`,
  copy: `<svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="1.3"><rect x="5.5" y="5.5" width="8" height="8" rx="1.5"/><path d="M10.5 3.5V3A1.5 1.5 0 0 0 9 1.5H4A1.5 1.5 0 0 0 2.5 3v5A1.5 1.5 0 0 0 4 9.5h.5"/></svg>`,
  edit: `<svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="1.3" stroke-linejoin="round"><path d="M10.6 2.6l2.8 2.8-7.6 7.6H3v-2.8z"/></svg>`,
  x: `<svg viewBox="0 0 16 16" aria-hidden="true" stroke="currentColor" stroke-width="1.4" stroke-linecap="round"><path d="M4.5 4.5l7 7M11.5 4.5l-7 7"/></svg>`,
  file: `<svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="1.2"><path d="M4 1.75h5l3 3v9.5H4z"/><path d="M9 1.75v3h3"/></svg>`,
  lines: `<svg viewBox="0 0 16 16" aria-hidden="true" stroke="currentColor" stroke-width="1.3" stroke-linecap="round"><path d="M3 4h10M3 8h10M3 12h6"/></svg>`,
  down: `<svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round"><path d="M8 3v10M4 9l4 4 4-4"/></svg>`,
  warn: `<svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="1.3"><path d="M8 2l6.5 11.5h-13z" stroke-linejoin="round"/><path d="M8 6.5v3M8 11.3v.4" stroke-linecap="round"/></svg>`,
};
const fill = `<svg class="ld ld-fill" viewBox="0 0 24 24" fill="none" stroke="currentColor" aria-hidden="true"><circle cx="12" cy="12" opacity="0.2" r="10.25" stroke-width="2.5"/><circle class="pie" cx="12" cy="12" pathLength="100" r="3.75" stroke-width="7.5" transform="rotate(-90 12 12)"/></svg>`;
// loading.dev stencil (CLAUDE.md: the assistant thinking, with a shimmering "Thinking" beside it).
const stencil = `<span class="ld-pix ld-stencil" aria-hidden="true"><span class="ld-pix-drawing"><span></span></span></span>`;
const SUGGESTIONS = ["Explain what this function does", "Validate the request body and answer 400 when it is not valid JSON", "Add logging and handle errors so nothing crashes"];

export function mountAgent(app: HTMLElement, vsc: Vsc) {
  const post = (m: FromPanel) => vsc.postMessage(m);
  const saved = (vsc.getState() as Partial<Draft> | undefined) ?? {};
  const draft: Draft = { text: saved.text ?? "", chips: saved.chips ?? [], sent: saved.sent ?? [] };
  const keep = () => vsc.setState(draft);
  const mac = navigator.platform.toLowerCase().includes("mac");
  let state: PanelState | undefined;
  let recall = -1; // index into draft.sent while Up/Down browses it

  app.innerHTML = `
<header class="chat-head">
  <span class="head-ico">${glyph.spark}</span>
  <div class="grow head-text"><div class="ell head-title" id="title">New conversation</div><div class="ell muted head-sub" id="sub"></div></div>
  <button type="button" class="icon" id="history" title="Past conversations">${glyph.history}</button>
  <button type="button" class="icon" id="new" title="New conversation">${glyph.plus}</button>
</header>
<main class="chat-scroll" id="scroll">
  <div class="chat-list" id="list" role="log" aria-live="polite"></div>
  <div class="welcome hidden" id="welcome"></div>
  <div class="thinking-row" id="thinking" aria-hidden="true">${stencil}<span class="glimmer">Thinking</span><span class="tab muted" id="elapsed"></span></div>
</main>
<button type="button" class="jump" id="jump" title="Jump to the latest message" tabindex="-1">${glyph.down}</button>
<footer class="composer-wrap">
  <div class="banner hidden" id="banner" role="alert"></div>
  <div class="composer-box" id="box">
    <div class="chips" id="chips"></div>
    <textarea id="prompt" rows="1" aria-label="Message the agent" spellcheck="true"></textarea>
    <div class="composer-foot">
      <button type="button" class="model" id="model" title=""><span class="dot"></span><span class="ell" id="modelLabel">Model…</span></button>
      <span class="grow"></span>
      <span class="muted hint" id="hint"></span>
      <button type="button" class="send" id="send" title="Send"><span class="gl">${glyph.send}</span><span class="spin">${fill}</span></button>
    </div>
  </div>
</footer>`;
  const $ = <T extends HTMLElement = HTMLElement>(id: string) => document.getElementById(id) as T;
  const scroll = $("scroll");
  const list = $("list");
  const input = $<HTMLTextAreaElement>("prompt");
  const send = $<HTMLButtonElement>("send");

  // ---- composer ----
  const sendOnEnter = () => state?.agent.sendOnEnter ?? true;
  const hint = () => ($("hint").textContent = sendOnEnter() ? "⏎ send · ⇧⏎ new line" : `${mac ? "⌘" : "Ctrl+"}⏎ send`);
  const grow = () => {
    input.style.height = "auto";
    input.style.height = `${Math.min(input.scrollHeight, Math.round(window.innerHeight * 0.4))}px`;
  };
  input.value = draft.text;
  input.addEventListener("input", () => {
    draft.text = input.value;
    recall = -1;
    keep();
    grow();
    drawSend();
  });
  const setText = (t: string) => {
    input.value = draft.text = t;
    keep();
    grow();
    drawSend();
    input.focus();
    input.setSelectionRange(t.length, t.length);
  };
  const submit = () => {
    const text = input.value.trim();
    if (!text || !state?.ready || state.agent.busy) return;
    post({ type: "ask", text, context: draft.chips });
    draft.sent = [text, ...draft.sent.filter((t) => t !== text)].slice(0, state.agent.promptHistory);
    draft.chips = [];
    recall = -1;
    setText("");
    drawChips();
    stick = true;
  };
  input.addEventListener("keydown", (e) => {
    if (e.isComposing || e.keyCode === 229) return; // an IME is composing: Enter picks a candidate
    if (e.key === "Enter") {
      const mod = e.metaKey || e.ctrlKey;
      if ((sendOnEnter() && !e.shiftKey && !e.altKey) || (!sendOnEnter() && mod)) {
        e.preventDefault();
        submit();
      }
      return;
    }
    // Up at the start (Down at the end) of the text recalls sent requests, like a shell.
    if ((e.key === "ArrowUp" || e.key === "ArrowDown") && !e.shiftKey && !e.altKey && !e.metaKey && !e.ctrlKey) {
      const up = e.key === "ArrowUp";
      const atEdge = up ? input.selectionStart === 0 && input.selectionEnd === 0 : input.selectionStart === input.value.length;
      if (!atEdge || (!up && recall < 0)) return;
      const next = up ? Math.min(recall + 1, draft.sent.length - 1) : recall - 1;
      if (next === recall || (up && !draft.sent.length)) return;
      e.preventDefault();
      recall = next;
      const t = next < 0 ? "" : draft.sent[next]!;
      input.value = draft.text = t;
      keep();
      grow();
      drawSend();
      const at = up ? 0 : t.length;
      input.setSelectionRange(at, at);
    }
    if (e.key === "Backspace" && input.selectionStart === 0 && input.selectionEnd === 0 && draft.chips.length) {
      draft.chips.pop(); // Backspace at the start removes the last chip, as in a token field
      keep();
      drawChips();
    }
  });
  send.addEventListener("click", submit);
  $("box").addEventListener("mousedown", (e) => {
    if (e.target === $("box") || (e.target as HTMLElement).classList.contains("composer-foot")) (e.preventDefault(), input.focus());
  });

  // Context chips: what Ask Agent brought along (a selection or a file).
  const drawChips = () => {
    const el = $("chips");
    el.innerHTML = draft.chips
      .map(
        (c, i) =>
          `<span class="chip" style="--i:${i}"><button type="button" class="chip-main" data-open="${esc(c.path)}" data-line="${c.start ?? ""}" title="${esc(c.text ? `${c.path}:${c.start}-${c.end}\n\n${c.text.slice(0, 400)}` : c.path)}"><span class="gl">${c.text ? glyph.lines : glyph.file}</span><span class="ell">${esc(label(c))}</span></button><button type="button" class="chip-x" data-unchip="${i}" title="Remove" aria-label="Remove ${esc(label(c))}">${glyph.x}</button></span>`,
      )
      .join("");
    el.classList.toggle("hidden", !draft.chips.length);
  };
  const addChip = (c: AgentContext) => {
    const same = (a: AgentContext) => a.path === c.path && a.start === c.start && a.end === c.end;
    if (draft.chips.some(same)) return;
    // Lines of a file replace a chip of the whole file: they are what you mean.
    draft.chips = [...draft.chips.filter((a) => !(c.start && a.path === c.path && !a.start)), c];
    keep();
    drawChips();
  };

  // ---- scrolling: follow new rows while at the bottom; else offer a jump ----
  let stick = true;
  scroll.addEventListener("scroll", () => {
    stick = scroll.scrollTop + scroll.clientHeight >= scroll.scrollHeight - 24;
    $("jump").classList.toggle("on", !stick);
  });
  const follow = () => {
    if (stick) scroll.scrollTop = scroll.scrollHeight;
  };
  $("jump").addEventListener("click", () => {
    scroll.scrollTo({ top: scroll.scrollHeight, behavior: matchMedia("(prefers-reduced-motion: reduce)").matches ? "auto" : "smooth" });
  });
  new ResizeObserver(follow).observe(list);

  // ---- clicks (everything the context menu does is also a click away) ----
  document.addEventListener("click", (e) => {
    const t = (e.target as HTMLElement).closest<HTMLElement>("[data-act],[data-open],[data-diff],[data-unchip],[data-suggest],[data-resume]");
    if (!t) return;
    const d = t.dataset;
    if (d.unchip !== undefined) {
      draft.chips.splice(Number(d.unchip), 1);
      keep();
      drawChips();
      input.focus();
    } else if (d.diff) post({ type: "diff", path: d.diff });
    else if (d.open) post({ type: "openAt", path: d.open, line: Number(d.line) || undefined });
    else if (d.suggest) setText(d.suggest);
    else if (d.resume) post({ type: "resume", id: d.resume });
    else if (d.act === "copy") {
      post({ type: "copy", text: t.closest<HTMLElement>("[data-text]")?.dataset.text ?? "" });
      t.classList.add("done");
      setTimeout(() => t.classList.remove("done"), 1200);
    } else if (d.act === "edit") setText(t.closest<HTMLElement>("[data-text]")?.dataset.text ?? "");
    else if (d.act === "review") post({ type: "reviewAgent" });
    else if (d.act === "undo") post({ type: "undoAgent" });
    else if (d.act === "retry") post({ type: "retry" });
    else if (d.act === "settings") post({ type: "aiSettings" });
    else if (d.act === "history") post({ type: "history" });
  });
  $("history").addEventListener("click", () => post({ type: "history" }));
  $("new").addEventListener("click", () => post({ type: "newConversation" }));
  $("model").addEventListener("click", () => post({ type: "aiSettings" }));

  // ---- rows, by key ----
  const files = () => new Set(state?.agent.files ?? []);
  const when = (at: number) => new Date(at).toLocaleString();
  const ctxAttr = (section: string, text?: string) => esc(JSON.stringify({ webviewSection: section, text, preventDefaultContextMenuItems: false }));
  const rowHTML = (it: AgentItem): string => {
    if (it.role === "user") {
      const chips = it.context?.length
        ? `<div class="msg-chips">${it.context.map((c) => `<button type="button" class="chip small" data-open="${esc(c.path)}" data-line="${c.start ?? ""}" title="${esc(c.path)}"><span class="gl">${c.text ? glyph.lines : glyph.file}</span><span class="ell">${esc(label(c))}</span></button>`).join("")}</div>`
        : "";
      return `<div class="row-user" data-text="${esc(it.text)}" data-vscode-context="${ctxAttr("user", it.text)}" title="${esc(when(it.at))}">
  <div class="bubble">${esc(it.text)}</div>${chips}
  <div class="acts"><button type="button" class="icon" data-act="edit" title="Edit and send again">${glyph.edit}</button><button type="button" class="icon" data-act="copy" title="Copy">${glyph.copy}</button></div>
</div>`;
    }
    if (it.role === "error")
      return `<div class="row-error" role="alert"><span class="gl">${glyph.warn}</span><div class="grow"><div>${esc(it.text)}</div><div class="err-acts"><button type="button" class="btn small primary" data-act="retry">Try again</button>${/ai\.coding|provider|model/i.test(it.text) ? `<button type="button" class="btn small" data-act="settings">Open AI settings</button>` : ""}</div></div></div>`;
    const ch = it.changed ?? [];
    const plus = ch.reduce((n, c) => n + c.added, 0);
    const minus = ch.reduce((n, c) => n + c.removed, 0);
    const card = ch.length
      ? `<div class="changes${it.undone ? " undone" : ""}" data-vscode-context="${ctxAttr(it.undo ? "changes-undo" : "changes")}">
  <div class="changes-head"><span class="grow">${it.undone ? "Undone: " : ""}${ch.length} file${ch.length === 1 ? "" : "s"} changed <span class="add">+${plus}</span> <span class="del">−${minus}</span></span>
    ${it.undone ? "" : `<button type="button" class="btn small" data-act="review" title="Open the diff of this edit">Review</button>`}${it.undo ? `<button type="button" class="btn small ghost" data-act="undo" title="Put the files back as they were before this edit">Undo</button>` : ""}</div>
  ${ch
    .map(
      (c) =>
        `<button type="button" class="change" ${c.kind === "deleted" || it.undone ? `data-open="${esc(c.path)}"` : `data-diff="${esc(c.path)}"`} title="${c.kind === "deleted" ? "Deleted" : "Show what changed"}"><span class="kind k-${c.kind}">${{ added: "A", modified: "M", deleted: "D" }[c.kind]}</span><span class="ell grow mono">${esc(c.path)}</span><span class="add tab">+${c.added}</span><span class="del tab">−${c.removed}</span></button>`,
    )
    .join("")}
</div>`
      : "";
    return `<div class="row-assistant" data-text="${esc(it.text)}" data-vscode-context="${ctxAttr("assistant", it.text)}" title="${esc(when(it.at))}">
  <div class="answer">${md(it.text, files())}</div>${card}
  <div class="acts left"><button type="button" class="icon" data-act="copy" title="Copy">${glyph.copy}</button></div>
</div>`;
  };
  const shown = new Map<string, { el: HTMLElement; html: string }>();
  const keyOf = (it: AgentItem, i: number) => `${it.at}:${it.role}:${i}`;
  const drawRows = (items: AgentItem[], animate: boolean) => {
    const keys = new Set<string>();
    let prev: Element | null = null;
    items.forEach((it, i) => {
      const key = keyOf(it, i);
      keys.add(key);
      const html = rowHTML(it);
      let row = shown.get(key);
      if (!row) {
        const el = document.createElement("div");
        el.className = `chat-row${animate ? " enter" : ""}`;
        el.innerHTML = html;
        row = { el, html };
        shown.set(key, row);
      } else if (row.html !== html) {
        row.el.innerHTML = html;
        row.html = html;
      }
      const want: Element | null = prev ? prev.nextElementSibling : list.firstElementChild;
      if (want !== row.el) list.insertBefore(row.el, want);
      prev = row.el;
    });
    for (const [k, r] of shown)
      if (!keys.has(k)) {
        r.el.remove();
        shown.delete(k);
      }
  };

  // ---- drawing ----
  let tick: ReturnType<typeof setInterval> | undefined;
  let busyTimer: ReturnType<typeof setTimeout> | undefined;
  let first = true;
  const drawSend = () => {
    const busy = !!state?.agent.busy;
    send.disabled = !input.value.trim() || !state?.ready || busy;
    send.title = !state?.ready ? "Loading the function…" : busy ? "The agent is answering" : `Send (${sendOnEnter() ? "Enter" : mac ? "⌘Enter" : "Ctrl+Enter"})`;
    if (!busy) {
      clearTimeout(busyTimer);
      busyTimer = undefined;
      send.classList.remove("busy");
    } else if (!busyTimer && !send.classList.contains("busy")) busyTimer = setTimeout(() => send.classList.add("busy"), state?.spinnerDelay ?? 300);
  };
  const draw = () => {
    const s = state;
    if (!s) return;
    const a = s.agent;
    $("title").textContent = a.title || (a.items.length ? "Conversation" : "New conversation");
    $("sub").textContent = `${s.name} · edits your working copy, never deploys`;
    // A row or two arriving springs in; a whole conversation (the first draw, or one resumed) just appears.
    const fresh = a.items.filter((it, i) => !shown.has(keyOf(it, i))).length;
    drawRows(a.items, !first && fresh <= 2);
    first = false;

    // Welcome: suggestions and recent conversations (Kilo's WelcomeEmptyState).
    const w = $("welcome");
    const empty = !a.items.length && !a.busy;
    w.classList.toggle("hidden", !empty);
    if (empty)
      w.innerHTML = `<div class="welcome-ico">${glyph.spark}</div>
<div class="welcome-title">What should change in ${esc(s.name)}?</div>
<div class="muted welcome-sub">The agent edits your working copy. You review the diff, test it, then deploy. Select code and press ${mac ? "⌥⌘I" : "Ctrl+Alt+I"} to ask about just those lines.</div>
<div class="suggest">${SUGGESTIONS.map((t, i) => `<button type="button" class="suggestion" style="--i:${i}" data-suggest="${esc(t)}">${esc(t)}</button>`).join("")}</div>
${
  a.history.length
    ? `<div class="recent"><div class="label">Recent</div>${a.history
        .slice(0, 3)
        .map((h) => `<button type="button" class="recent-row" data-resume="${esc(h.id)}"><span class="ell grow">${esc(h.title)}</span><span class="muted tab">${h.count}</span></button>`)
        .join("")}${a.history.length > 3 ? `<button type="button" class="linkish" data-act="history">All ${a.history.length} conversations…</button>` : ""}</div>`
    : ""
}`;

    // Thinking: stencil, a shimmering label and the seconds so far.
    const th = $("thinking");
    th.classList.toggle("on", a.busy);
    clearInterval(tick);
    if (a.busy && a.since) {
      const t = () => ($("elapsed").textContent = `${Math.max(0, Math.floor((Date.now() - a.since!) / 1000))}s`);
      t();
      tick = setInterval(t, 1000);
    }

    // The model the agent asks (the coding tasks' choice), and how to fix it when there is none.
    const m = a.model;
    $("modelLabel").textContent = m?.label ?? "Model…";
    $("model").title = m?.detail ?? "Reading which model the agent asks…";
    $("model").classList.toggle("bad", !!m?.problem);
    const banner = $("banner");
    banner.classList.toggle("hidden", !m?.problem);
    if (m?.problem) banner.innerHTML = `<span class="gl">${glyph.warn}</span><span class="grow">${esc(m.problem)}</span><button type="button" class="btn small" data-act="settings">Open AI settings</button>`;

    input.placeholder = !s.ready ? "Loading the function…" : a.items.length ? "Ask for another change…" : `Ask the agent to change ${s.name}…`;
    hint();
    drawSend();
    requestAnimationFrame(follow);
  };

  window.addEventListener("message", (e: MessageEvent<ToPanel>) => {
    const m = e.data;
    if (m.type === "state") {
      state = m.state;
      draw();
    } else if (m.type === "context") addChip(m.add);
    else if (m.type === "prefill") setText(m.text);
    else if (m.type === "focus") input.focus();
  });
  drawChips();
  hint();
  grow();
  requestAnimationFrame(() => input.focus());
}
