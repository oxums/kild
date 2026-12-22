// Consumers: everything that takes messages from the queue. Push targets
// (Kild posts each message; their state says why one waits or is paused and
// what to do), pull clients seen lately (address and user agent, pulls, a
// long poll waiting now), and functions with a queue trigger on it.
import { ArrowRightLeft, Cable, Download, SquareFunction } from "lucide-react";
import type { MouseEvent, ReactNode } from "react";
import { useResource } from "@/api/queries";
import { canvasHandle } from "@/canvas/handle";
import { ago } from "@/lib/format";
import { cn } from "@/lib/cn";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Tip } from "@/ui/tooltip";
import { connectServiceMenu } from "./connect";
import { compact } from "./logic";
import { useQueue } from "./queries";
import type { PushStateName, QueuePushState } from "./types";

const tone: Record<PushStateName, { dot: string; label: string }> = {
  running: { dot: "bg-live", label: "Delivering" },
  waiting: { dot: "bg-warning", label: "Waiting" },
  paused: { dot: "bg-fg-faint", label: "Paused" },
};

function Section({ icon: Icon, title, count, children, empty }: { icon: typeof Cable; title: string; count: number; children: ReactNode; empty: ReactNode }) {
  return (
    <section className="flex flex-col gap-1.5">
      <h3 className="flex h-6 items-center gap-1.5 text-xs font-medium text-fg-muted">
        <Icon size={13} aria-hidden className="text-fg-subtle" />
        {title}
        <span className="font-mono text-2xs text-fg-subtle tabular">{count}</span>
      </h3>
      {count ? <ul className="flex flex-col gap-1">{children}</ul> : <p className="rounded-md bg-tint/[0.03] px-3 py-2.5 text-xs text-pretty text-fg-subtle">{empty}</p>}
    </section>
  );
}

function PushRow({ envId, p }: { envId: string; p: QueuePushState }) {
  const r = useResource(envId, p.target);
  const t = tone[p.state] ?? tone.paused;
  return (
    <li className="rounded-md bg-surface px-3 py-2 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex h-5 items-center gap-2 text-xs">
        <span className={cn("size-1.5 shrink-0 rounded-full", t.dot)} aria-hidden />
        <button type="button" className="truncate font-medium text-fg hover:underline" onClick={() => r && canvasHandle.get()?.openResource(r.id)} disabled={!r}>
          {r?.name ?? p.target}
        </button>
        <span className="text-fg-subtle">{t.label}</span>
        <span className="flex-1" />
        <Tip content={`Delivered ${p.delivered}, failed ${p.failed} since Kild started`}>
          <span className="font-mono text-2xs text-fg-muted tabular">
            {compact(p.delivered)} <span className="text-fg-subtle">ok</span> · <span className={p.failed ? "text-danger" : undefined}>{compact(p.failed)}</span> <span className="text-fg-subtle">failed</span>
          </span>
        </Tip>
      </div>
      {(p.message || p.lastError) && (
        <div className="mt-1 text-2xs text-pretty text-fg-subtle">
          {p.message && <div>{p.message}</div>}
          {p.lastError && <div className="font-mono break-words text-danger">{p.lastError}</div>}
          <div className="mt-0.5">{ago(p.at)}</div>
        </div>
      )}
    </li>
  );
}

export function ConsumersTab({ envId, queueId }: { envId: string; queueId: string }) {
  const v = useQueue(queueId).data;
  if (!v) return null;
  const connect = (e: MouseEvent<HTMLButtonElement>) => {
    const b = e.currentTarget.getBoundingClientRect();
    const m = connectServiceMenu(envId, queueId);
    openContextMenu({ clientX: b.left, clientY: b.bottom + 4 }, m.kind === "submenu" ? m.items : []);
  };
  return (
    <div className="flex flex-col gap-5">
      <Section
        icon={ArrowRightLeft}
        title="Push targets"
        count={v.push.length}
        empty={
          <>
            Kild can post each message to a service or function and count a 2xx as acknowledged.{" "}
            <button type="button" className="text-accent hover:underline" onClick={() => canvasHandle.get()?.openResource(queueId, "settings")}>
              Add one in Settings › Push
            </button>
            .
          </>
        }
      >
        {v.push.map((p) => (
          <PushRow key={p.target} envId={envId} p={p} />
        ))}
      </Section>
      <Section
        icon={Download}
        title="Pull clients"
        count={v.consumers.length}
        empty="No client has pulled lately. A service pulls with QUEUE_URL and QUEUE_TOKEN, or with an SQS client once the connection string is on in Settings; connect one to stage its variables."
      >
        {v.consumers.map((c) => (
          <li key={c.client} className="flex h-9 items-center gap-2 rounded-md bg-surface px-3 text-xs shadow-[0_0_0_1px_var(--color-line)]">
            <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-fg-muted" title={c.client}>
              {c.client}
            </span>
            {c.waiting && <span className="shrink-0 rounded-full bg-live/15 px-1.5 text-2xs text-live">long poll</span>}
            <span className="shrink-0 font-mono text-2xs text-fg-subtle tabular">{compact(c.pulls)} pulls</span>
            <span className="w-[7ch] shrink-0 text-right text-2xs text-fg-subtle tabular">{ago(c.lastPull)}</span>
          </li>
        ))}
      </Section>
      <Section icon={SquareFunction} title="Function triggers" count={v.functions.length} empty="No function has a queue trigger on this queue. Add one in a function's Triggers.">
        {v.functions.map((f) => (
          <li key={f.functionId}>
            <button
              type="button"
              onClick={() => canvasHandle.get()?.openResource(f.functionId)}
              className="flex h-9 w-full items-center gap-2 rounded-md bg-surface px-3 text-left text-xs shadow-[0_0_0_1px_var(--color-line)] transition-[background-color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.04] active:scale-[0.99]"
            >
              <span className="min-w-0 flex-1 truncate font-medium text-fg">{f.name}</span>
              <span className="shrink-0 text-2xs text-fg-subtle">{f.batchSize ? `batches of ${f.batchSize}` : "one at a time"}</span>
            </button>
          </li>
        ))}
      </Section>
      <Button size="sm" variant="secondary" icon={Cable} className="self-start" onClick={connect}>
        Connect a service…
      </Button>
    </div>
  );
}
