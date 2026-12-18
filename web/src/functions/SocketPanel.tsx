// The Test tab's WebSocket mode: connect to the deployed function through
// Kild's test socket (socket.ts), send text, JSON or binary messages and
// watch a live transcript. Shaped after the WebSocket clients people already
// know (Postman's and Insomnia's message composer and timeline): a composer
// with a format picker, a transcript of sent and received rows with times and
// sizes, and close codes spelled out (RFC 6455 §7.4.1). Sent messages are
// remembered per function in this browser (ui.functions.websocket.history).
import { ArrowDown, ArrowUp, ChevronDown, Copy, History, Plug, Send, Trash2, Unplug } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { type ReactNode, useEffect, useLayoutEffect, useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { bytes, duration } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { copyText } from "@/panel/CopyButton";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { Field, Input, Textarea } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { SwapLabel } from "@/ui/swap-label";
import { functionsApi, type FunctionView } from "./api";
import { parseHeaders } from "./logic";
import {
  closeText,
  encodeMessage,
  hexPreview,
  jsSnippetOf,
  loadHistory,
  type MessageFormat,
  parseProtocols,
  prettyJSON,
  remember,
  saveHistory,
  type SocketEntry,
  type SocketPhase,
  TestSocket,
  websocatOf,
} from "./socket";

export interface SocketTestState {
  path: string;
  headers: string;
  protocols: string;
}

const formats: { value: MessageFormat; label: string }[] = [
  { value: "text", label: "Text" },
  { value: "json", label: "JSON" },
  { value: "base64", label: "Base64" },
  { value: "hex", label: "Hex" },
];

const phaseLabel: Record<SocketPhase, string> = { idle: "Not connected", connecting: "Connecting…", open: "Connected", closing: "Closing…", closed: "Disconnected" };
const phaseDot: Record<SocketPhase, string> = { idle: "bg-fg-faint", connecting: "bg-warning", open: "bg-live", closing: "bg-warning", closed: "bg-fg-faint" };

const time = (at: number) => {
  const d = new Date(at);
  return `${d.toLocaleTimeString([], { hour12: false })}.${String(d.getMilliseconds()).padStart(3, "0")}`;
};

export function SocketPanel({ fn, lead, state, set }: { fn: FunctionView; lead: ReactNode; state: SocketTestState; set(p: Partial<SocketTestState>): void }) {
  const maxRows = useSetting("ui.functions.websocket.transcript");
  const maxHistory = useSetting("ui.functions.websocket.history");
  const [phase, setPhase] = useState<SocketPhase>("idle");
  const [rows, setRows] = useState<SocketEntry[]>([]);
  const [draft, setDraft] = useState("");
  const [format, setFormat] = useState<MessageFormat>("text");
  const [history, setHistory] = useState(() => loadHistory(fn.id));
  const sock = useRef<TestSocket | null>(null);
  const list = useRef<HTMLOListElement>(null);
  const stick = useRef(true);
  const spring = useSpring("bouncy");
  const live = phase === "connecting" || phase === "open" || phase === "closing";
  const enc = draft ? encodeMessage(draft, format) : undefined;
  const encError = enc && "error" in enc ? enc.error : undefined;
  const [path, query] = state.path.split("?", 2) as [string, string | undefined];
  const protocols = parseProtocols(state.protocols);
  const sent = rows.filter((r) => r.kind === "out").length;
  const got = rows.filter((r) => r.kind === "in").length;

  useEffect(() => () => sock.current?.dispose(), []);
  useLayoutEffect(() => {
    const el = list.current;
    if (el && stick.current) el.scrollTop = el.scrollHeight;
  }, [rows]);

  const connect = () => {
    sock.current?.dispose();
    const s = new TestSocket({ factory: () => functionsApi.testSocket(fn.id), onEntry: (e) => setRows((r) => [...r, e].slice(-maxRows)), onPhase: setPhase });
    sock.current = s;
    stick.current = true;
    return s.connect({ path: path || "/", query, headers: parseHeaders(state.headers), protocols });
  };
  const send = (text = draft, f = format) => {
    const m = encodeMessage(text, f);
    if ("error" in m || !sock.current?.send(m)) return;
    setHistory((h) => {
      const next = remember(h, { text, format: f }, maxHistory);
      saveHistory(fn.id, next);
      return next;
    });
  };
  const copyMenu = (): MenuEntry[] => [
    { kind: "item", label: "Copy as websocat", icon: Copy, onSelect: () => void copyText(websocatOf(fn, location.origin, state.path, protocols, parseHeaders(state.headers)), "websocat command") },
    { kind: "item", label: "Copy as JavaScript", icon: Copy, onSelect: () => void copyText(jsSnippetOf(fn, location.origin, state.path, protocols), "JavaScript snippet") },
  ];
  const transcriptMenu = useContextMenu(() => [
    ...copyMenu(),
    { kind: "separator" },
    { kind: "item", label: "Clear transcript", icon: Trash2, disabled: rows.length ? false : "Nothing to clear yet.", onSelect: () => setRows([]) },
  ]);

  return (
    <>
      <div className="flex items-center gap-2">
        {lead}
        <span className="flex-1" />
        <DropdownMenu
          align="end"
          entries={copyMenu()}
          trigger={
            <Button size="sm" variant="ghost" iconRight={ChevronDown}>
              Copy as…
            </Button>
          }
        />
        <Button size="sm" variant={live ? "secondary" : "primary"} disabled={!fn.serving} onClick={live ? () => sock.current?.close() : connect}>
          <SwapLabel
            active={live ? "off" : "on"}
            items={{
              on: (
                <>
                  <Plug size={14} aria-hidden /> Connect
                </>
              ),
              off: (
                <>
                  <Unplug size={14} aria-hidden /> Disconnect
                </>
              ),
            }}
          />
        </Button>
      </div>
      {!fn.serving && <p className="text-xs text-fg-subtle">Deploy the function first; the socket connects to the deployed code.</p>}

      <div className="flex gap-2">
        <Input aria-label="Path and query" mono className="flex-1" value={state.path} placeholder="/chat?room=1" disabled={live} onChange={(e) => set({ path: e.target.value })} />
        <Input aria-label="Subprotocols" mono className="w-40" value={state.protocols} placeholder="Subprotocols" title="Sec-WebSocket-Protocol: comma-separated, in order of preference" disabled={live} onChange={(e) => set({ protocols: e.target.value })} />
      </div>
      <Field label="Headers" htmlFor="k-fn-ws-headers" hint="One per line: Name: value. Sent with the handshake.">
        <Textarea id="k-fn-ws-headers" mono rows={1} value={state.headers} placeholder="Authorization: Bearer …" disabled={live} onChange={(e) => set({ headers: e.target.value })} />
      </Field>

      {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: Copy as… and Clear are buttons too */}
      <section aria-label="Transcript" onContextMenu={transcriptMenu} className="rounded-[12px] bg-surface shadow-[0_0_0_1px_var(--color-line)]">
        <div className="flex h-9 items-center gap-2 border-b border-line px-3 text-xs">
          <motion.span key={phase} initial={{ scale: 0.4 }} animate={{ scale: 1 }} transition={spring} className={cn("size-2 rounded-full", phaseDot[phase], phase === "connecting" && "animate-pulse")} aria-hidden />
          <span className="text-fg-muted">{phaseLabel[phase]}</span>
          <span className="flex-1" />
          <span className="text-2xs text-fg-subtle tabular" title="Messages sent and received">
            ↑ {sent} · ↓ {got}
          </span>
          <IconButton label="Clear transcript" icon={Trash2} size="icon-sm" disabled={!rows.length} onClick={() => setRows([])} />
        </div>
        <ol
          ref={list}
          onScroll={(e) => {
            const el = e.currentTarget;
            stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 24;
          }}
          className="h-64 overflow-auto py-1"
        >
          {!rows.length && <li className="grid h-full place-items-center px-6 text-center text-xs text-fg-subtle">Connect, then send a message. What the function sends back shows up here.</li>}
          <AnimatePresence initial={false}>
            {rows.map((r) => (
              <Row key={r.id} r={r} onResend={(t, f) => send(t, f)} onEdit={(t, f) => (setDraft(t), setFormat(f))} />
            ))}
          </AnimatePresence>
        </ol>
      </section>

      <div className="flex flex-col gap-1.5">
        <div className="flex items-center gap-2">
          <Segmented size="sm" aria-label="Message format" value={format} onChange={setFormat} items={formats} />
          <span className="flex-1" />
          <DropdownMenu
            align="end"
            entries={
              history.length
                ? history.map((h) => ({ kind: "item" as const, label: h.text.length > 60 ? `${h.text.slice(0, 60)}…` : h.text, onSelect: () => (setDraft(h.text), setFormat(h.format)) }))
                : [{ kind: "label", label: "Messages you send are remembered here" }]
            }
            trigger={<IconButton label="Recent messages" icon={History} size="icon-sm" />}
          />
          <Button size="sm" variant="primary" icon={Send} disabled={phase !== "open" || !draft || !!encError} onClick={() => send()}>
            Send
          </Button>
        </div>
        <Textarea
          aria-label="Message"
          mono
          rows={3}
          value={draft}
          placeholder={format === "json" ? '{"type": "ping"}' : format === "hex" ? "48 65 6c 6c 6f" : format === "base64" ? "SGVsbG8=" : "Hello"}
          onChange={(e) => setDraft(e.target.value)}
          onKeyDown={(e) => {
            if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
              e.preventDefault();
              e.stopPropagation(); // the panel's ⌘Enter runs HTTP tests
              send();
            } else if (e.key === "ArrowUp" && !draft && history[0]) {
              e.preventDefault();
              setDraft(history[0].text);
              setFormat(history[0].format);
            }
          }}
        />
        <p className={cn("h-4 truncate text-2xs", encError ? "text-danger" : "text-fg-subtle")}>
          {encError ?? (enc && !("error" in enc) ? `${bytes(enc.size)}${enc.binary ? " binary" : ""} · ⌘Enter sends` : "⌘Enter sends · ↑ recalls the last message")}
        </p>
      </div>
    </>
  );
}

function Row({ r, onResend, onEdit }: { r: SocketEntry; onResend(text: string, f: MessageFormat): void; onEdit(text: string, f: MessageFormat): void }) {
  const spring = useSpring("snappy");
  const [open, setOpen] = useState(false);
  const draftOf = (): [string, MessageFormat] | undefined =>
    r.kind === "out" || r.kind === "in" ? (r.binary ? [r.data, "base64"] : [r.data, prettyJSON(r.data) ? "json" : "text"]) : undefined;
  const onContextMenu = useContextMenu(() => {
    const d = draftOf();
    if (!d) return [];
    return [
      { kind: "item", label: "Copy message", icon: Copy, onSelect: () => void copyText(d[0], "message") },
      { kind: "item", label: "Send again", icon: Send, onSelect: () => onResend(d[0], d[1]) },
      { kind: "item", label: "Edit and send", onSelect: () => onEdit(d[0], d[1]) },
    ];
  });
  let body: ReactNode;
  switch (r.kind) {
    case "out":
    case "in": {
      const pretty = !r.binary && open ? prettyJSON(r.data) : undefined;
      body = (
        <>
          {r.kind === "out" ? <ArrowUp size={12} className="mt-0.5 shrink-0 text-accent" aria-label="Sent" /> : <ArrowDown size={12} className="mt-0.5 shrink-0 text-live" aria-label="Received" />}
          <button type="button" onClick={() => setOpen(!open)} className="k-ring min-w-0 flex-1 rounded-sm text-left">
            {r.binary ? (
              <span className="font-mono text-[11px] text-fg-muted">
                <span className="mr-1.5 rounded-full bg-tint/[0.07] px-1.5 text-2xs">binary</span>
                {hexPreview(r.data, open ? 4096 : 32)}
              </span>
            ) : (
              <span className={cn("block font-mono text-[11.5px] leading-[1.5] whitespace-pre-wrap break-all text-fg", !open && "line-clamp-3")}>{pretty ?? (r.data || <span className="text-fg-subtle">(empty)</span>)}</span>
            )}
          </button>
          <span className="shrink-0 text-2xs text-fg-subtle tabular">{bytes(r.size)}</span>
        </>
      );
      break;
    }
    case "open":
      body = (
        <p className="flex-1 text-xs text-live">
          Connected (101){r.protocol && <span className="ml-1.5 rounded-full bg-live/12 px-1.5 font-mono text-2xs">{r.protocol}</span>}
        </p>
      );
      break;
    case "refused":
      body = (
        <div className="min-w-0 flex-1 text-xs">
          <p className="text-danger">
            <span className="mr-1.5 rounded-full bg-danger/14 px-1.5 font-mono text-[11px] tabular">{r.status || "—"}</span>
            {r.error ?? "The function didn't accept the WebSocket."}
          </p>
          {r.body && <pre className="mt-1 max-h-32 overflow-auto font-mono text-[11px] whitespace-pre-wrap text-fg-muted">{r.binary ? "(binary body)" : (prettyJSON(r.body) ?? r.body)}</pre>}
        </div>
      );
      break;
    case "closed": {
      const ws = r.invocation?.websocket;
      body = (
        <div className="min-w-0 flex-1 text-xs">
          <p className={r.code === 1000 || r.code === 1001 || r.code === 1005 ? "text-fg-muted" : "text-danger"}>
            Closed <span className="font-mono tabular">{r.code}</span> by {r.by}
            {r.reason && <>: {r.reason}</>}
            {r.invocation && <span className="text-fg-subtle"> · after {duration(r.invocation.durationMs)}</span>}
          </p>
          <p className="text-2xs text-fg-subtle">
            {closeText(r.code)}
            {ws && ` ${ws.messagesIn} in (${bytes(ws.bytesIn)}), ${ws.messagesOut} out (${bytes(ws.bytesOut)}).`}
          </p>
        </div>
      );
      break;
    }
    case "error":
      body = (
        <div className="min-w-0 flex-1 text-xs">
          <p className="text-danger">{r.title}</p>
          {r.detail && <p className="text-2xs text-fg-muted">{r.detail}</p>}
        </div>
      );
      break;
  }
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: messages are selectable text, and the composer resends
    <motion.li
      onContextMenu={onContextMenu}
      initial={{ opacity: 0, y: 4 }}
      animate={{ opacity: 1, y: 0 }}
      transition={spring}
      className="flex items-start gap-2 px-3 py-1 hover:bg-tint/[0.03]"
    >
      <span className="w-[86px] shrink-0 pt-px font-mono text-[10.5px] text-fg-faint tabular">{time(r.at)}</span>
      {body}
    </motion.li>
  );
}
