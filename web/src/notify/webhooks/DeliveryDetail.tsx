// One delivery opened: the attempts as a timeline (newest last, the chosen
// one highlighted), and for the chosen attempt the request (headers, exact
// body) and the response (status, headers, body). Redeliver answers inline.
import { useQueryClient } from "@tanstack/react-query";
import { Braces, CircleAlert, CircleCheck, Hand, RotateCw, SquareTerminal } from "lucide-react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { copy } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { InlineResultView } from "./Endpoints";
import { curlOf, ms, prettyJson, prettyText } from "./logic";
import { Code, Countdown, CopyButton } from "./parts";
import { errText, redeliver, useDelivery } from "./queries";
import { setHookUi, useHookUi } from "./store";
import type { WebhookAttempt, WebhookDelivery } from "./types";

type Side = "request" | "response";

export function DeliveryDetail({ id }: { id: string }) {
  const q = useDelivery(id);
  if (q.error)
    return (
      <div className="flex items-start gap-2 rounded-sm bg-danger/10 px-3 py-2 text-xs text-danger" role="alert">
        <CircleAlert size={13} className="mt-px shrink-0" />
        <span className="text-pretty">Couldn't load this delivery: {errText(q.error)}</span>
      </div>
    );
  if (!q.data) return <DetailSkeleton />;
  return <Loaded d={q.data} />;
}

/** The same outline as the loaded detail, so the row doesn't jump twice. */
function DetailSkeleton() {
  return (
    <div className="flex gap-4" aria-busy>
      <div className="flex w-52 shrink-0 flex-col gap-2">
        <Skeleton className="h-4 w-32" />
        <Skeleton className="h-10 w-full" />
        <Skeleton className="h-10 w-full" />
      </div>
      <div className="flex min-w-0 flex-1 flex-col gap-2">
        <Skeleton className="h-6 w-44 rounded-full" />
        <Skeleton className="h-40 w-full" />
      </div>
    </div>
  );
}

function Loaded({ d }: { d: WebhookDelivery }) {
  const qc = useQueryClient();
  const [pick, setPick] = useState<number | null>(null);
  const [side, setSide] = useState<Side>("response");
  const result = useHookUi((s) => s.redeliveries[d.id]);
  const a = d.attempts.find((x) => x.n === pick) ?? d.attempts.at(-1);

  return (
    <div className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-2xs text-fg-subtle">
        <span className="flex items-center gap-0.5">
          webhook-id <code className="font-mono text-fg-muted select-all">{d.id}</code>
          <CopyButton text={d.id} label="Copy webhook-id" />
        </span>
        <span>
          format <span className="font-mono text-fg-muted">{d.format}</span>
        </span>
        {d.eventSeq !== undefined && (
          <span>
            event <span className="font-mono text-fg-muted">#{d.eventSeq}</span>
          </span>
        )}
        <span>{new Date(d.createdAt).toLocaleString()}</span>
        {d.nextAttemptAt && (d.status === "retrying" || d.status === "pending") && (
          <span className="text-restarting">
            next attempt <Countdown at={d.nextAttemptAt} className="font-mono tabular-nums" />
          </span>
        )}
        <span className="ml-auto flex items-center gap-1">
          <Button size="xs" variant="ghost" icon={Braces} onClick={() => copy(prettyJson(d.body), "payload")}>
            Copy payload
          </Button>
          {a && (
            <Button size="xs" variant="ghost" icon={SquareTerminal} onClick={() => copy(curlOf(d, a), "curl command")}>
              Copy as curl
            </Button>
          )}
          <Button size="xs" icon={RotateCw} onClick={() => redeliver(qc, d.id)}>
            Redeliver
          </Button>
        </span>
      </div>
      <InlineResultView r={result} onDismiss={() => setHookUi((s) => ({ redeliveries: Object.fromEntries(Object.entries(s.redeliveries).filter(([k]) => k !== d.id)) }))} />

      <div className="flex gap-4">
        <ol aria-label="Attempts" className="relative flex w-52 shrink-0 flex-col gap-0.5">
          {!d.attempts.length && <li className="px-2 py-1.5 text-xs text-fg-subtle">Not sent yet: the first attempt is queued.</li>}
          {d.attempts.map((x, i) => (
            <li key={x.n} className="relative">
              {i < d.attempts.length - 1 && <span aria-hidden className="absolute top-6 bottom-[-6px] left-[13px] w-px bg-line-strong" />}
              <button
                type="button"
                aria-current={x.n === a?.n || undefined}
                onClick={() => setPick(x.n)}
                className={cn(
                  "relative flex w-full items-start gap-2 rounded-sm px-1.5 py-1 text-left outline-none k-ring",
                  "transition-[background-color] duration-[calc(140ms*var(--k-dur,1))] ease-out",
                  x.n === a?.n ? "bg-white/[0.07]" : "hover:bg-white/[0.04]",
                )}
              >
                <span className={cn("mt-0.5 grid size-3.5 shrink-0 place-items-center rounded-full ring-4 ring-surface", x.ok ? "bg-live text-bg" : "bg-danger text-bg")}>
                  {x.ok ? <CircleCheck size={10} strokeWidth={3} /> : <CircleAlert size={10} strokeWidth={3} />}
                </span>
                <span className="min-w-0 flex-1">
                  <span className="flex items-center gap-1.5 text-xs">
                    <span className="text-fg">#{x.n}</span>
                    <span className={cn("font-mono text-2xs", x.ok ? "text-live" : "text-danger")}>{x.statusCode ?? x.errorCode ?? "error"}</span>
                    <span className="ml-auto font-mono text-2xs text-fg-subtle tabular-nums">{ms(x.durationMs)}</span>
                  </span>
                  <span className="flex items-center gap-1 text-2xs text-fg-subtle">
                    {new Date(x.at).toLocaleTimeString()}
                    {x.manual && (
                      <span className="inline-flex items-center gap-0.5 text-fg-muted">
                        <Hand size={10} /> manual
                      </span>
                    )}
                  </span>
                </span>
              </button>
            </li>
          ))}
        </ol>

        <div className="flex min-w-0 flex-1 flex-col gap-2">
          {a ? <AttemptView d={d} a={a} side={side} onSide={setSide} /> : <Section title="Body (queued)" text={prettyJson(d.body)} />}
        </div>
      </div>
    </div>
  );
}

function AttemptView({ d, a, side, onSide }: { d: WebhookDelivery; a: WebhookAttempt; side: Side; onSide: (s: Side) => void }) {
  const res = prettyText(a.responseBody);
  return (
    <>
      {a.error && (
        <div className="flex items-start gap-2 rounded-sm bg-danger/10 px-2.5 py-2 text-xs" role="note">
          <CircleAlert size={13} className="mt-px shrink-0 text-danger" />
          <p className="text-pretty text-fg-muted">
            {a.errorCode && <span className="mr-1 rounded-[4px] bg-danger/15 px-1 font-mono text-2xs text-danger">{a.errorCode}</span>}
            {a.error}
          </p>
        </div>
      )}
      <div className="flex items-center gap-2">
        <Segmented<Side>
          aria-label="Request or response"
          size="sm"
          value={side}
          onChange={onSide}
          items={[
            { value: "request", label: "Request" },
            { value: "response", label: a.statusCode ? `Response ${a.statusCode}` : "Response" },
          ]}
        />
        <span className="min-w-0 truncate font-mono text-2xs text-fg-subtle" title={a.url}>
          POST {a.url}
        </span>
      </div>
      {side === "request" ? (
        <>
          <Headers h={a.requestHeaders} />
          <Section title="Body" text={prettyJson(d.body)} copyLabel="Copy body" copyText={JSON.stringify(d.body)} />
        </>
      ) : a.statusCode ? (
        <>
          <Headers h={a.responseHeaders ?? {}} />
          <Section title={a.truncated ? "Body (cut at webhooks.log.body_limit)" : "Body"} text={res.text} json={res.json} />
        </>
      ) : (
        <p className="rounded-sm bg-white/[0.03] px-3 py-3 text-xs text-fg-subtle">No response: the request never got an answer ({a.errorCode ?? "error"}).</p>
      )}
    </>
  );
}

function Headers({ h }: { h: Record<string, string> }) {
  const keys = Object.keys(h).sort((a, b) => a.localeCompare(b));
  if (!keys.length) return <p className="text-2xs text-fg-subtle">No headers.</p>;
  return (
    <dl className="grid grid-cols-[minmax(0,max-content)_minmax(0,1fr)] gap-x-3 rounded-sm bg-canvas px-3 py-2 font-mono text-[11.5px] leading-[1.55] shadow-[inset_0_0_0_1px_var(--color-line)]">
      {keys.map((k) => (
        <div key={k} className="contents">
          <dt className="truncate text-[#9cc4ff]">{k}</dt>
          <dd className="break-all text-fg-muted select-text">{h[k]}</dd>
        </div>
      ))}
    </dl>
  );
}

function Section({ title, text, json = true, copyLabel, copyText }: { title: string; text: string; json?: boolean; copyLabel?: string; copyText?: string }) {
  return (
    <div className="flex flex-col gap-1">
      <div className="flex h-6 items-center justify-between text-2xs text-fg-subtle">
        <span>{title}</span>
        {text && <CopyButton text={copyText ?? text} label={copyLabel ?? "Copy"} />}
      </div>
      <Code text={text || "(empty)"} json={json && !!text} />
    </div>
  );
}
