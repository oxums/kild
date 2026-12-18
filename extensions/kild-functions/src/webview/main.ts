// The Kild webviews' page (bundled to media/panel.js): the Test request form
// and the Ask agent conversation, the two things VS Code's native views
// cannot draw (Changes, Invocations and Logs are native tree views). The
// page draws the state the extension posts and sends actions back; inputs
// survive reloads through the webview's own state. It looks like VS Code
// itself: theme variables only, codicon-sized glyphs, 22–26 px rows, no boxes.
import type { TestBody } from "../api";
import type { FromPanel, PanelState, ToPanel } from "../protocol";

declare function acquireVsCodeApi(): { postMessage(m: FromPanel): void; getState(): unknown; setState(s: unknown): void };
const vsc = acquireVsCodeApi();
(window as unknown as { kildPanel: boolean }).kildPanel = true; // the page's fallback (panel.ts) stays hidden
const view = document.body.dataset.view === "agent" ? "agent" : "test";

type Form = { target: "development" | "deployed"; trigger: "http" | "schedule" | "queue"; method: string; path: string; body: string; messages: string; cron: string; prompt: string };
const form: Form = {
  target: "development",
  trigger: "http",
  method: "GET",
  path: "/",
  body: "",
  messages: '[{"hello": "world"}]',
  cron: "",
  prompt: "",
  ...((vsc.getState() as Partial<Form>) ?? {}),
};
const keep = () => vsc.setState(form);
const post = (m: FromPanel) => vsc.postMessage(m);
const mac = navigator.platform.toLowerCase().includes("mac");
const key = (k: string) => (mac ? k.replace("Ctrl+", "⌘").replace("Alt+", "⌥") : k);

const esc = (s: string) => s.replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]!);
const $ = <T extends HTMLElement = HTMLElement>(sel: string) => document.querySelector(sel) as T;

// loading.dev spinners (CLAUDE.md): classic = building, fill = waiting on the network, umbra = the agent thinking.
const classic = `<span class="ld ld-classic" aria-hidden="true">${"<i></i>".repeat(12)}</span>`;
const fill = `<svg class="ld ld-fill" viewBox="0 0 24 24" fill="none" stroke="currentColor" aria-hidden="true"><circle cx="12" cy="12" opacity="0.2" r="10.25" stroke-width="2.5"/><circle class="pie" cx="12" cy="12" pathLength="100" r="3.75" stroke-width="7.5" transform="rotate(-90 12 12)"/></svg>`;
const umbra = `<span class="ld-umbra" aria-hidden="true"><span class="ld-umbra-drawing"><span></span></span></span>`;
const glyph = {
  play: `<svg viewBox="0 0 16 16" aria-hidden="true"><path fill="currentColor" d="M4 2.5v11l9-5.5z"/></svg>`,
  send: `<svg viewBox="0 0 16 16" aria-hidden="true"><path fill="currentColor" d="M1.7 2.2l12.6 5.3c.4.2.4.8 0 1L1.7 13.8c-.4.2-.9-.2-.7-.7L2.8 8 1 2.9c-.2-.5.3-.9.7-.7zM3.9 8.6l-1.2 3.6L11.6 8.6zm0-1.2h7.7L2.7 3.8z"/></svg>`,
  ok: `<svg viewBox="0 0 16 16" aria-hidden="true"><path fill="currentColor" d="M6.3 11.3L3 8l1-1 2.3 2.3L12 3.6l1 1z"/></svg>`,
  bad: `<svg viewBox="0 0 16 16" aria-hidden="true"><circle cx="8" cy="8" r="6" fill="none" stroke="currentColor" stroke-width="1.4"/><path stroke="currentColor" stroke-width="1.4" d="M8 4.6v4.1M8 10.4v1.1"/></svg>`,
  stop: `<svg viewBox="0 0 16 16" aria-hidden="true"><rect x="4" y="4" width="8" height="8" rx="1.5" fill="currentColor"/></svg>`,
};
const btn = (id: string, label: string, cls = "", icon = "", title = "") =>
  `<button type="button" class="btn ${cls}" id="${id}" title="${esc(title)}">${icon ? `<span class="gl">${icon}</span>` : ""}<span class="lbl">${label}</span><span class="spin">${fill}</span></button>`;

// ---- markup ----
const app = $("#app");
if (view === "test")
  app.innerHTML = `
<div class="seg" id="target" role="group" aria-label="What to test"><span class="thumb"></span><button type="button" data-v="development" title="Your saved working copy, run as a development copy">Working copy</button><button type="button" data-v="deployed" title="The version that serves traffic now">Deployed</button></div>
<div class="seg" id="trigger" role="group" aria-label="Trigger"><span class="thumb"></span><button type="button" data-v="http">HTTP</button><button type="button" data-v="schedule">Schedule</button><button type="button" data-v="queue">Queue</button></div>
<div class="fields">
  <div class="row" id="httpRow"><select class="in" id="method" aria-label="Method">${["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"].map((m) => `<option>${m}</option>`).join("")}</select><input class="in mono grow" id="path" aria-label="Path and query" placeholder="/path?query" spellcheck="false"></div>
  <textarea class="in mono" id="body" rows="2" placeholder="Body (optional)" aria-label="Request body" spellcheck="false"></textarea>
  <textarea class="in mono" id="messages" rows="2" placeholder="Messages: a JSON array, or one per line" aria-label="Queue messages" spellcheck="false"></textarea>
  <input class="in mono" id="cron" placeholder="Cron (empty: its first schedule)" aria-label="Cron expression" spellcheck="false">
</div>
<div class="row">${btn("run", "Run", "primary grow", glyph.play, `Run the test (${key("Ctrl+Alt+T")})`)}</div>
<div class="build hidden" id="build" role="status" aria-live="polite">
  <div class="row"><span class="ico" id="buildSpin"></span><span class="grow ell" id="buildText"></span><span class="tab muted" id="buildTime"></span><button type="button" class="icon" id="cancelTest" title="Cancel the build and stop the development copy">${glyph.stop}</button></div>
  <pre class="mono log" id="buildLog"></pre>
</div>
<div class="err hidden" id="testErr" role="alert"></div>
<div id="result"></div>`;
else
  app.innerHTML = `
<div class="msgs" id="msgs" aria-live="polite"></div>
<div class="done hidden" id="agentDone"></div>
<div class="err hidden" id="agentErr" role="alert"></div>
<div class="composer">
  <textarea class="in" id="prompt" rows="2" placeholder="Ask the agent to change this function…" aria-label="What should the agent change" title="It edits your working copy and never deploys. ${key("Ctrl+Enter")} to send"></textarea>
  <div class="row end">${btn("ask", "Send", "primary", glyph.send, `Send (${key("Ctrl+Enter")})`)}</div>
</div>`;

const bindInput = (id: keyof Form, el: HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement | null) => {
  if (!el) return;
  el.value = String(form[id]);
  el.addEventListener("input", () => {
    (form as Record<string, unknown>)[id] = el.value;
    keep();
  });
};
bindInput("method", $<HTMLSelectElement>("#method"));
bindInput("path", $<HTMLInputElement>("#path"));
bindInput("body", $<HTMLTextAreaElement>("#body"));
bindInput("messages", $<HTMLTextAreaElement>("#messages"));
bindInput("cron", $<HTMLInputElement>("#cron"));
bindInput("prompt", $<HTMLTextAreaElement>("#prompt"));

// A segmented control whose thumb springs to the chosen option (transform only: no layout shift).
const seg = (id: string, k: "target" | "trigger") => {
  const el = $(`#${id}`);
  if (!el) return;
  const place = () => {
    const on = el.querySelector<HTMLButtonElement>(`button[data-v="${form[k]}"]`);
    el.querySelectorAll("button").forEach((b) => b.setAttribute("aria-pressed", String(b === on)));
    const thumb = el.querySelector<HTMLElement>(".thumb")!;
    if (on) {
      thumb.style.width = `${on.offsetWidth}px`;
      thumb.style.transform = `translateX(${on.offsetLeft}px)`;
    }
  };
  el.addEventListener("click", (e) => {
    const v = (e.target as HTMLElement).closest("button")?.dataset.v;
    if (!v) return;
    (form as Record<string, unknown>)[k] = v;
    keep();
    place();
    layout();
  });
  requestAnimationFrame(() => {
    place();
    requestAnimationFrame(() => el.classList.add("ready")); // animate from now on, not on first paint
  });
  new ResizeObserver(place).observe(el);
};
seg("target", "target");
seg("trigger", "trigger");

const layout = () => {
  if (view !== "test") return;
  $("#httpRow").classList.toggle("hidden", form.trigger !== "http");
  $("#body").classList.toggle("hidden", form.trigger !== "http");
  $("#messages").classList.toggle("hidden", form.trigger !== "queue");
  $("#cron").classList.toggle("hidden", form.trigger !== "schedule");
  draw();
};

// A button shows its spinner only once the request has taken spinnerDelay (Kild's network-wait rule).
const busyTimers = new Map<string, ReturnType<typeof setTimeout>>();
const setBusy = (id: string, busy: boolean) => {
  const b = $<HTMLButtonElement>(`#${id}`);
  if (!b) return;
  b.disabled = busy || b.dataset.off === "1";
  if (!busy) {
    clearTimeout(busyTimers.get(id));
    busyTimers.delete(id);
    b.classList.remove("busy");
  } else if (!busyTimers.has(id)) busyTimers.set(id, setTimeout(() => b.classList.add("busy"), state?.spinnerDelay ?? 300));
};
// Disabled honestly: the tooltip says why.
const setOff = (id: string, off: boolean, why: string, title: string) => {
  const b = $<HTMLButtonElement>(`#${id}`);
  if (!b) return;
  b.dataset.off = off ? "1" : "";
  b.disabled = off || b.classList.contains("busy");
  b.title = off ? why : title;
};

const run = () => {
  if (state?.test.busy) return;
  const body: TestBody = { trigger: form.trigger };
  if (form.trigger === "http") Object.assign(body, splitPath(form.path), { method: form.method, body: form.body || undefined });
  if (form.trigger === "queue") {
    const t = form.messages.trim();
    try {
      const v = JSON.parse(t || "[]");
      body.messages = Array.isArray(v) ? v : [v];
    } catch {
      body.messages = t.split("\n").filter((l) => l.trim());
    }
  }
  if (form.trigger === "schedule" && form.cron.trim()) body.cron = form.cron.trim();
  post({ type: "test", body, target: form.target });
};
const ask = () => {
  const text = form.prompt.trim();
  if (!text || state?.agent.busy) return;
  post({ type: "ask", text });
  form.prompt = "";
  $<HTMLTextAreaElement>("#prompt").value = "";
  keep();
};
$("#run")?.addEventListener("click", run);
$("#cancelTest")?.addEventListener("click", () => post({ type: "cancelTest" }));
for (const id of ["#path", "#cron"]) $(id)?.addEventListener("keydown", (e) => (e as KeyboardEvent).key === "Enter" && run());
$("#ask")?.addEventListener("click", ask);
$("#prompt")?.addEventListener("keydown", (e) => {
  if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
    e.preventDefault();
    ask();
  }
});
document.addEventListener("click", (e) => {
  const t = (e.target as HTMLElement).closest<HTMLElement>("[data-diff],[data-open],[data-undo]");
  if (!t) return;
  if (t.dataset.diff) post({ type: "diff", path: t.dataset.diff });
  else if (t.dataset.open) post({ type: "open", path: t.dataset.open });
  else if (t.dataset.undo) post({ type: "undoAgent" });
});

function splitPath(p: string) {
  const [path, query] = (p.trim() || "/").split("?", 2);
  return { path: path!.startsWith("/") ? path : `/${path}`, query: query ?? undefined };
}
function prettyBody(body: string, type = "") {
  if (!type.includes("json")) return body;
  try {
    return JSON.stringify(JSON.parse(body), null, 2);
  } catch {
    return body;
  }
}

// ---- drawing ----
let state: PanelState | undefined;
let tick: ReturnType<typeof setInterval> | undefined;

function draw() {
  const s = state;
  if (!s) return;
  if (view === "test") drawTest(s);
  else drawAgent(s);
}

function drawTest(s: PanelState) {
  setBusy("run", s.test.busy);
  const dev = form.target === "development";
  setOff("run", !s.ready || (!dev && !s.serving), !s.ready ? "Loading the function…" : "Not deployed yet: test your working copy instead", `Run the test (${key("Ctrl+Alt+T")})`);
  const b = s.test.build;
  $("#build").classList.toggle("hidden", !b);
  clearInterval(tick);
  if (b) {
    const what = { none: "Starting", waiting: "Waiting for its turn", building: "Building the development copy", starting: "Starting the development copy", ready: "Running the test", failed: "The build failed", cancelled: "Cancelled" }[b.state];
    const ended = b.state === "failed" || b.state === "cancelled";
    $("#buildSpin").innerHTML = ended ? `<span class="bad">${glyph.bad}</span>` : b.state === "ready" ? fill : classic;
    $("#buildText").textContent = what;
    $("#buildText").title = b.message ?? "";
    const time = () => ($("#buildTime").textContent = `${Math.max(0, Math.round((Date.now() - b.since) / 1000))}s`);
    time();
    if (!ended) tick = setInterval(time, 1000);
    const log = $("#buildLog");
    const stick = log.scrollTop + log.clientHeight >= log.scrollHeight - 4;
    log.textContent = b.lines.map((l) => `${l.stream && l.stream !== "build" ? `[${l.stream}] ` : ""}${l.text ?? ""}`).join("\n") || "Waiting for the first log line…";
    if (stick) log.scrollTop = 1e9;
    $<HTMLButtonElement>("#cancelTest").disabled = ended;
  }
  $("#testErr").classList.toggle("hidden", !s.test.error);
  $("#testErr").textContent = s.test.error ?? "";
  const r = s.test.result;
  $("#result").innerHTML = r
    ? `<div class="result"><div class="row"><span class="pill s${String(r.status)[0] ?? 0}">${r.status || "—"}</span><span class="tab muted">${r.invocation.durationMs} ms</span><span class="grow"></span><span class="tag${r.invocation.detail?.startsWith("development") ? " dev" : ""}">${r.invocation.detail?.startsWith("development") ? "working copy" : "deployed"}</span></div>
       ${r.invocation.error ? `<pre class="mono bad">${esc(r.invocation.error)}</pre>` : ""}
       <div class="label">Body${r.base64 ? " · base64" : ""}</div><pre class="mono">${esc(prettyBody(r.body, r.headers["content-type"])) || '<span class="muted">Empty</span>'}</pre>
       ${r.invocation.logs?.length ? `<div class="label">Logs</div><pre class="mono">${esc(r.invocation.logs.join("\n"))}</pre>` : ""}</div>`
    : "";
}

function drawAgent(s: PanelState) {
  const items = s.agent.items;
  $("#msgs").innerHTML =
    (items.length
      ? items.map((m) => `<div class="msg ${m.role === "user" ? "user" : "assistant"}">${esc(m.text.split("\n\nThe lines I selected")[0]!)}</div>`).join("")
      : `<div class="empty muted">Describe a change; you review the diff before anything deploys.</div>`) +
    (s.agent.busy ? `<div class="thinking">${umbra}<span class="glimmer">Thinking</span></div>` : "");
  $("#msgs").scrollTop = 1e9;
  const done = $("#agentDone");
  done.classList.toggle("hidden", !s.agent.changed.length);
  if (s.agent.changed.length)
    done.innerHTML = `<span class="ok gl">${glyph.ok}</span><span class="grow files">${s.agent.changed.map((p) => `<button type="button" class="file" data-diff="${esc(p)}" title="Show what changed">${esc(p)}</button>`).join("")}</span>${s.agent.canUndo ? `<button type="button" class="btn ghost" data-undo="1" title="Put the files back as they were before this edit">Undo</button>` : ""}`;
  $("#agentErr").classList.toggle("hidden", !s.agent.error);
  $("#agentErr").textContent = s.agent.error ?? "";
  setBusy("ask", s.agent.busy);
  setOff("ask", !s.ready, "Loading the function…", `Send (${key("Ctrl+Enter")})`);
}

window.addEventListener("message", (e: MessageEvent<ToPanel>) => {
  const m = e.data;
  if (m.type === "state") {
    state = m.state;
    draw();
  } else if (m.type === "focus" && m.section === "agent") $<HTMLTextAreaElement>("#prompt")?.focus();
});
layout();
post({ type: "ready" });
