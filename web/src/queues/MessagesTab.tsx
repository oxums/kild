// Messages: browse by state (Ready / In flight / Dead, the states every queue
// console splits on: SQS, RabbitMQ, Cloudflare), oldest first, a page at a time
// (scrolling to the end loads the next). Peeking never leases a message, so
// browsing never changes delivery (Cloudflare's "list messages" rule). A row
// opens the peek sheet; its context menu has the fast actions; checkboxes
// select several for a bulk retry or move, and the bulk bar names the count
// (Trigger.dev's bulk actions). The bar's row is always there, so selecting
// never moves the list.
import { Copy, Eraser, Hash, Inbox, RotateCcw, Send, Skull, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { copyText } from "@/canvas/ops";
import { CopyButton } from "@/panel/CopyButton";
import { Checkbox } from "@/envs/parts";
import { ago } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { attributeText, bodyText, compact, decodeBody, flatten, hexDump, isDelayed, preview, toBase64, visibleSelection } from "./logic";
import { deadLetter, requeue } from "./ops";
import { Tick } from "./parts";
import { useMessages, useQueue } from "./queries";
import { openQueueDialog } from "./store";
import type { MessageState, QueueMessage } from "./types";

const states: { value: MessageState; label: string }[] = [
  { value: "ready", label: "Ready" },
  { value: "inflight", label: "In flight" },
  { value: "dead", label: "Dead" },
];
const stateWord: Record<MessageState, string> = { ready: "ready", inflight: "in flight", dead: "dead" };

export function MessagesTab({ envId, queueId }: { envId: string; queueId: string }) {
  const [state, setState] = useState<MessageState>("ready");
  const v = useQueue(queueId).data;
  const q = useMessages(queueId, state);
  const list = useMemo(() => flatten(q.data?.pages), [q.data]);
  const [selected, setSelected] = useState<ReadonlySet<string>>(new Set());
  const [peek, setPeek] = useState<QueueMessage | null>(null);
  const chosen = visibleSelection(selected, list);
  const counts: Record<MessageState, number> = { ready: v?.stats.ready ?? 0, inflight: v?.stats.inflight ?? 0, dead: v?.stats.dead ?? 0 };

  const pick = (s: MessageState) => {
    setState(s);
    setSelected(new Set());
  };
  const toggle = (id: string, on: boolean) =>
    setSelected((cur) => {
      const n = new Set(cur);
      if (on) n.add(id);
      else n.delete(id);
      return n;
    });
  const all = list.length > 0 && chosen.length === list.length;
  const clear = () => setSelected(new Set());
  const done = (ok: boolean) => ok && clear();

  // The next page when the end of the list scrolls into view.
  const end = useRef<HTMLDivElement>(null);
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = q;
  useEffect(() => {
    const el = end.current;
    if (!el || !hasNextPage) return;
    const io = new IntersectionObserver((es) => es.some((e) => e.isIntersecting) && !isFetchingNextPage && void fetchNextPage(), { rootMargin: "200px" });
    io.observe(el);
    return () => io.disconnect();
  }, [hasNextPage, isFetchingNextPage, fetchNextPage]);

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-2">
      <div className="flex h-8 items-center gap-2">
        <Segmented<MessageState> aria-label="Message state" size="sm" value={state} onChange={pick} items={states} />
        <span className="ml-1 inline-flex items-baseline gap-1 text-2xs text-fg-subtle">
          <Tick value={compact(counts[state])} className="min-w-[4ch] justify-items-end font-mono text-fg-muted" />
          {stateWord[state]}
        </span>
        <span className="flex-1" />
        {state === "dead" && (
          <Tip content="Every dead letter back to ready, attempts reset">
            <Button size="xs" variant="ghost" icon={RotateCcw} disabled={!counts.dead} onClick={() => requeue(envId, queueId)}>
              Retry all
            </Button>
          </Tip>
        )}
        <Button size="xs" variant="secondary" icon={Send} onClick={() => openQueueDialog({ kind: "send", queueId })}>
          Send…
        </Button>
        <IconButton label="Purge messages…" icon={Eraser} variant="ghost" size="icon-sm" onClick={() => openQueueDialog({ kind: "purge", queueId })} />
      </div>

      {/* Always one row high: the hint, or the bulk actions once something is selected. */}
      <div className="flex h-7 items-center gap-2 rounded-md px-1.5 text-2xs">
        {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- Checkbox renders the input inside */}
        <label className="flex items-center gap-2" title={all ? "Select none" : "Select every loaded message"}>
          <Checkbox checked={all} disabled={!list.length} label="Select all loaded messages" onChange={(on) => setSelected(on ? new Set(list.map((m) => m.id)) : new Set())} />
        </label>
        <BulkBar
          count={chosen.length}
          state={state}
          onRetry={() => requeue(envId, queueId, chosen).then(done)}
          onKill={() => deadLetter(envId, queueId, chosen).then(done)}
          onClear={clear}
        />
      </div>

      <div className="min-h-0 flex-1 overflow-y-auto [scrollbar-width:thin]" style={{ scrollbarGutter: "stable" }}>
        {q.isPending ? (
          <div className="flex flex-col gap-1.5" aria-busy aria-label="Loading messages">
            {[0, 1, 2, 3, 4].map((i) => (
              <Skeleton key={i} className="h-11 w-full" />
            ))}
          </div>
        ) : q.isError ? (
          <EmptyState icon={X} title="Couldn't list messages" body={q.error instanceof Error ? q.error.message : String(q.error)} action={<Button onClick={() => q.refetch()}>Try again</Button>} />
        ) : !list.length ? (
          <Empty state={state} queueId={queueId} />
        ) : (
          <ul className="flex flex-col gap-0.5">
            {list.map((m) => (
              <MessageRow
                key={m.id}
                m={m}
                envId={envId}
                queueId={queueId}
                checked={selected.has(m.id)}
                bulk={selected.has(m.id) && chosen.length > 1 ? chosen : null}
                onCheck={(on) => toggle(m.id, on)}
                onPeek={() => setPeek(m)}
              />
            ))}
          </ul>
        )}
        <div ref={end} className="grid h-10 place-items-center">
          {hasNextPage && (
            <Button size="xs" variant="ghost" onClick={() => fetchNextPage()}>
              Load more
            </Button>
          )}
        </div>
      </div>
      <PeekSheet envId={envId} queueId={queueId} m={peek} onClose={() => setPeek(null)} />
    </div>
  );
}

function BulkBar({ count, state, onRetry, onKill, onClear }: { count: number; state: MessageState; onRetry(): Promise<unknown>; onKill(): Promise<unknown>; onClear(): void }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <div className="relative h-full min-w-0 flex-1">
      <AnimatePresence initial={false} mode="popLayout">
        {count ? (
          <motion.div
            key="bulk"
            className="absolute inset-0 flex items-center gap-1"
            initial={{ opacity: 0, y: reduce ? 0 : 4 }}
            animate={{ opacity: 1, y: 0 }}
            exit={{ opacity: 0, y: reduce ? 0 : -4, transition: { duration: 0.1 } }}
            transition={spring}
          >
            <span className="mr-1 font-medium text-fg tabular">{count} selected</span>
            {state === "dead" ? (
              <Button size="xs" variant="secondary" icon={RotateCcw} onClick={onRetry}>
                Retry {count}
              </Button>
            ) : (
              <Button size="xs" variant="secondary" icon={Skull} onClick={onKill}>
                Move {count} to dead letters…
              </Button>
            )}
            <span className="flex-1" />
            <Button size="xs" variant="ghost" onClick={onClear}>
              Clear
            </Button>
          </motion.div>
        ) : (
          <motion.span
            key="hint"
            className="absolute inset-0 flex items-center text-fg-subtle"
            initial={{ opacity: 0 }}
            animate={{ opacity: 1 }}
            exit={{ opacity: 0, transition: { duration: 0.1 } }}
            transition={spring}
          >
            Oldest first · peeking never changes delivery · right-click a row for its actions
          </motion.span>
        )}
      </AnimatePresence>
    </div>
  );
}

function Empty({ state, queueId }: { state: MessageState; queueId: string }) {
  const body: Record<MessageState, string> = {
    ready: "Nothing waits for a consumer. Messages services publish show up here until one takes them.",
    inflight: "No consumer holds a message right now. A pulled message stays here until it is acknowledged or its visibility timeout runs out.",
    dead: "No dead letters. A message lands here after its last delivery attempt fails, or when you move it here by hand.",
  };
  return (
    <EmptyState
      icon={state === "dead" ? Skull : Inbox}
      title={state === "dead" ? "No dead letters" : `No ${stateWord[state]} messages`}
      body={body[state]}
      action={
        state === "ready" ? (
          <Button size="sm" variant="secondary" icon={Send} onClick={() => openQueueDialog({ kind: "send", queueId })}>
            Send a test message
          </Button>
        ) : undefined
      }
    />
  );
}

/** The fast actions on one message (also on the peek sheet's footer). With several selected, the bulk ones come first. */
function messageMenu(envId: string, queueId: string, m: QueueMessage, peek: () => void, bulk: string[] | null): MenuEntry[] {
  const dead = m.state === "dead";
  return [
    ...(bulk
      ? [
          { kind: "label", label: `${bulk.length} selected` } as MenuEntry,
          dead
            ? ({ kind: "item", label: `Retry ${bulk.length}`, icon: RotateCcw, onSelect: () => void requeue(envId, queueId, bulk) } as MenuEntry)
            : ({ kind: "item", label: `Move ${bulk.length} to dead letters…`, icon: Skull, danger: true, onSelect: () => void deadLetter(envId, queueId, bulk) } as MenuEntry),
          { kind: "separator" } as MenuEntry,
        ]
      : []),
    { kind: "item", label: "Peek", icon: Inbox, onSelect: peek },
    { kind: "item", label: "Retry", icon: RotateCcw, disabled: dead ? false : "Only dead letters can be retried: this one is still being delivered", onSelect: () => void requeue(envId, queueId, [m.id]) },
    { kind: "item", label: "Move to dead letter", icon: Skull, disabled: dead ? "Already a dead letter" : false, onSelect: () => void deadLetter(envId, queueId, [m.id]) },
    { kind: "separator" },
    { kind: "item", label: "Copy id", icon: Hash, onSelect: () => copyText(m.id, "message id") },
    { kind: "item", label: "Copy body", icon: Copy, disabled: decodeBody(m).kind === "empty" ? "The body is empty" : false, onSelect: () => copyText(bodyText(m), "body") },
  ];
}

function MessageRow({
  m,
  envId,
  queueId,
  checked,
  bulk,
  onCheck,
  onPeek,
}: {
  m: QueueMessage;
  envId: string;
  queueId: string;
  checked: boolean;
  bulk: string[] | null;
  onCheck(on: boolean): void;
  onPeek(): void;
}) {
  const chars = useSetting("ui.queues.preview_chars");
  const menu = useContextMenu(() => messageMenu(envId, queueId, m, onPeek, bulk));
  const delayed = isDelayed(m);
  const tries = m.attempts > 0;
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: Peek is the row's button, the rest are in the peek sheet
    <li
      onContextMenu={menu}
      className={cn(
        "group flex h-11 items-center gap-2.5 rounded-md px-1.5 transition-[background-color] duration-[calc(120ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.04]",
        checked && "bg-accent/[0.07] hover:bg-accent/[0.1]",
      )}
    >
      {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- Checkbox renders the input inside */}
      <label className="flex items-center">
        <Checkbox checked={checked} label={`Select message ${m.id}`} onChange={onCheck} />
      </label>
      <button type="button" onClick={onPeek} className="flex min-w-0 flex-1 flex-col items-start gap-0.5 text-left outline-none focus-visible:ring-2 focus-visible:ring-accent/60">
        <span className="flex w-full min-w-0 items-center gap-2">
          <span className="truncate font-mono text-[11px] text-fg-muted">{m.id}</span>
          {m.group && <span className="shrink-0 rounded-full bg-tint/[0.06] px-1.5 text-2xs text-fg-subtle">{m.group}</span>}
          {delayed && <span className="shrink-0 text-2xs text-fg-subtle">delayed {ago(m.visibleAt).replace(" ago", "")}</span>}
          <span className="flex-1" />
          {tries && (
            <Tip content={m.lastError ? `Last error: ${m.lastError}` : `Delivered ${m.attempts} of ${m.maxAttempts || "unlimited"} times`}>
              <span className={cn("shrink-0 font-mono text-2xs tabular", m.state === "dead" ? "text-danger" : "text-warning")}>
                {m.attempts}/{m.maxAttempts || "∞"}
              </span>
            </Tip>
          )}
          <span className="w-[7ch] shrink-0 text-right text-2xs text-fg-subtle tabular">{ago(m.createdAt)}</span>
        </span>
        <span className="w-full truncate text-xs text-fg">{preview(m, chars)}</span>
      </button>
    </li>
  );
}

type View = "text" | "hex" | "base64";

function PeekSheet({ envId, queueId, m, onClose }: { envId: string; queueId: string; m: QueueMessage | null; onClose(): void }) {
  // Keep the last message while the sheet slides out.
  const [shown, setShown] = useState(m);
  if (m && m !== shown) setShown(m);
  const x = m ?? shown;
  return (
    <Sheet
      open={!!m}
      onOpenChange={(o) => !o && onClose()}
      title={x ? <span className="font-mono text-sm">{x.id}</span> : "Message"}
      description={x ? `${stateWord[x.state]} · ${x.contentType || "no content type"} · ${x.size} bytes` : undefined}
      footer={x ? <PeekActions envId={envId} queueId={queueId} m={x} onDone={onClose} /> : undefined}
    >
      {x && <PeekBody key={x.id} m={x} />}
    </Sheet>
  );
}

function PeekActions({ envId, queueId, m, onDone }: { envId: string; queueId: string; m: QueueMessage; onDone(): void }) {
  const dead = m.state === "dead";
  return (
    <div className="flex items-center gap-2">
      <Button size="sm" variant="ghost" icon={Hash} onClick={() => copyText(m.id, "message id")}>
        Copy id
      </Button>
      <Button size="sm" variant="ghost" icon={Copy} disabled={decodeBody(m).kind === "empty"} onClick={() => copyText(bodyText(m), "body")}>
        Copy body
      </Button>
      <span className="flex-1" />
      {dead ? (
        <Button size="sm" variant="primary" icon={RotateCcw} onClick={() => requeue(envId, queueId, [m.id]).then((ok) => ok && onDone())}>
          Retry
        </Button>
      ) : (
        <Button size="sm" variant="secondary" icon={Skull} onClick={() => deadLetter(envId, queueId, [m.id]).then((ok) => ok && onDone())}>
          Move to dead letter
        </Button>
      )}
    </div>
  );
}

function Meta({ label, children }: { label: string; children: ReactNode }) {
  return (
    <>
      <dt className="text-fg-subtle">{label}</dt>
      <dd className="min-w-0 truncate font-mono text-fg-muted">{children}</dd>
    </>
  );
}

/** What an SQS client sent beside the body. */
function Attributes({ m }: { m: QueueMessage }) {
  const list = Object.entries(m.attributes ?? {}).toSorted(([a], [b]) => a.localeCompare(b));
  if (!list.length) return null;
  return (
    <section className="flex flex-col gap-1">
      <h3 className="text-xs font-medium text-fg-muted">
        Attributes <span className="font-mono text-2xs text-fg-subtle tabular">{list.length}</span>
      </h3>
      <ul>
        {list.map(([name, a]) => {
          const text = attributeText(a);
          return (
            <li key={name} className="flex min-h-7 items-center gap-2 border-b border-line/60 text-[11px] last:border-0">
              <span className="w-36 shrink-0 truncate font-mono text-fg-muted" title={name}>
                {name}
              </span>
              <span className="w-16 shrink-0 truncate text-2xs text-fg-subtle" title={a.type}>
                {a.type}
              </span>
              <span className="min-w-0 flex-1 truncate font-mono text-fg" title={text}>
                {text || <span className="text-fg-subtle">(empty)</span>}
              </span>
              <CopyButton text={text} what={`the attribute ${name}`} />
            </li>
          );
        })}
      </ul>
    </section>
  );
}

function PeekBody({ m }: { m: QueueMessage }) {
  const hexMax = useSetting("ui.queues.hex_max_bytes");
  const d = useMemo(() => decodeBody(m), [m]);
  const [view, setView] = useState<View>(d.kind === "binary" ? "hex" : "text");
  const bytes = useMemo(() => (d.kind === "binary" ? d.bytes : new TextEncoder().encode(d.kind === "empty" ? "" : d.text)), [d]);
  const dump = useMemo(() => (view === "hex" ? hexDump(bytes, hexMax) : null), [view, bytes, hexMax]);
  const text = view === "base64" ? toBase64(bytes) : d.kind === "json" || d.kind === "text" ? d.text : "";
  const delayed = isDelayed(m);
  return (
    <div className="flex min-h-0 flex-col gap-4 px-5 pb-4">
      <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-xs">
        <Meta label="Sequence">{m.seq}</Meta>
        <Meta label="Published">{new Date(m.createdAt).toLocaleString()}</Meta>
        <Meta label={m.state === "inflight" ? "Visible again" : delayed ? "Delivered at" : "Visible since"}>{new Date(m.visibleAt).toLocaleString()}</Meta>
        <Meta label="Attempts">
          {m.attempts} of {m.maxAttempts || "unlimited"}
        </Meta>
        {m.group && <Meta label="Group">{m.group}</Meta>}
        {m.dedupId && <Meta label="Deduplication id">{m.dedupId}</Meta>}
      </dl>
      <Attributes m={m} />
      {m.lastError && (
        <div className="rounded-md bg-danger/10 px-3 py-2 text-xs text-pretty">
          <div className="mb-0.5 font-medium text-danger">Last error</div>
          <div className="font-mono text-[11px] break-words whitespace-pre-wrap text-fg-muted">{m.lastError}</div>
        </div>
      )}
      <div className="flex items-center gap-2">
        <span className="text-xs font-medium text-fg-muted">Body</span>
        <span className="flex-1" />
        <Segmented<View>
          aria-label="Body view"
          size="sm"
          value={view}
          onChange={setView}
          items={[
            { value: "text", label: d.kind === "json" ? "JSON" : "Text", disabled: d.kind === "binary" ? "Not text: view it as hex or base64" : undefined },
            { value: "hex", label: "Hex" },
            { value: "base64", label: "Base64" },
          ]}
        />
      </div>
      <pre className="min-h-24 overflow-auto rounded-md bg-surface-2 p-3 font-mono text-[11px] leading-[1.55] text-fg shadow-[inset_0_0_0_1px_var(--color-line)] [scrollbar-width:thin]">
        {d.kind === "empty" ? <span className="text-fg-subtle">(empty body)</span> : dump ? dump.lines.join("\n") : text}
        {dump && dump.more > 0 && <span className="text-fg-subtle">{`\n… ${dump.more} more bytes (ui.queues.hex_max_bytes). Copy body copies all of them.`}</span>}
      </pre>
    </div>
  );
}
