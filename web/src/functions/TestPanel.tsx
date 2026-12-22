// Test-invoke: run the deployed function with an HTTP request, a schedule
// firing or a queue batch, and see what it answered (status, headers, body,
// its first log lines). Nothing touches the real queue or schedule. Like the
// AWS Lambda console's test events, plus "Copy as curl". WebSocket mode
// (SocketPanel) connects to the function and keeps a live transcript.
import { Play, Terminal } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { duration } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { copyText } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Field, Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { toast } from "@/ui/toast";
import { functionsApi, type FunctionRunnerView, type FunctionTestResult, type FunctionView, type Spec, type Trigger } from "./api";
import { curlOf, parseHeaders, parseMessages, takesComponent, toneOf, triggersOf } from "./logic";
import { SocketPanel } from "./SocketPanel";

/** What the Test tab runs: a trigger, or a WebSocket session. */
export type TestKind = Trigger | "websocket";

export interface TestState {
  trigger: TestKind;
  method: string;
  path: string;
  headers: string;
  body: string;
  messages: string;
  cron: string;
  /** WebSocket subprotocols, comma-separated. */
  protocols: string;
}

export const emptyTest: TestState = { trigger: "http", method: "GET", path: "/", headers: "", body: "", messages: '{"hello": "world"}', cron: "", protocols: "" };

const methods = ["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"].map((m) => ({ value: m, label: m }));
const labels: Record<string, string> = { http: "HTTP", websocket: "WebSocket", schedule: "Schedule", queue: "Queue" };

/** runner: the one the deployed function is on, which is what a test calls. */
export function TestPanel({ fn, spec, runner, dirty, state, setState }: { fn: FunctionView; spec: Spec; runner: FunctionRunnerView | undefined; dirty: boolean; state: TestState; setState(s: TestState): void }) {
  const [result, setResult] = useState<FunctionTestResult | null>(null);
  const spring = useSpring("bouncy");
  const set = (p: Partial<TestState>) => setState({ ...state, ...p });
  const kinds: TestKind[] = triggersOf(spec);
  kinds.splice(1, 0, "websocket");
  const noSocket =
    spec.tier === "process"
      ? "A process function's container takes WebSockets at its own domain; the Test tab connects to isolate functions (f/deno, f/workerd)."
      : takesComponent(runner, fn.spec, fn.code)
        ? "A WebAssembly component answers HTTP and can't take WebSockets: use a function on f/deno or f/workerd for them."
        : undefined;
  const trigger = kinds.includes(state.trigger) && !(noSocket && state.trigger === "websocket") ? state.trigger : "http";
  const msgs = parseMessages(state.messages);
  const seg = (
    <Segmented
      size="sm"
      aria-label="Trigger"
      value={trigger}
      onChange={(v) => set({ trigger: v })}
      items={kinds.map((k) => ({
        value: k,
        label: labels[k],
        disabled: k === "websocket" ? noSocket : undefined,
      }))}
    />
  );

  if (trigger === "websocket")
    return (
      <div className="flex flex-col gap-3">
        {dirty && <p className="text-2xs text-fg-subtle">The socket connects to the deployed code. Deploy to test your edits.</p>}
        <SocketPanel key={fn.id} fn={fn} lead={seg} state={state} set={set} />
      </div>
    );

  const run = async () => {
    if (trigger === "queue" && msgs.error) return toast({ title: "Fix the test messages", description: msgs.error, tone: "info" });
    const [path, query] = state.path.split("?", 2) as [string, string | undefined];
    try {
      setResult(
        await functionsApi.test(fn.id, {
          trigger,
          method: state.method,
          path: path || "/",
          query,
          headers: parseHeaders(state.headers),
          body: state.body || undefined,
          messages: trigger === "queue" ? msgs.messages : undefined,
          cron: trigger === "schedule" ? state.cron || spec.schedules?.[0]?.cron : undefined,
        }),
      );
    } catch (e) {
      toast({ title: "Couldn't run the test", description: errorText(e), tone: "danger" });
    }
  };
  const curl = () => curlOf(fn, location.origin, state.method, state.path, state.body);

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- panel-wide ⌘Enter runs the test; the Run button is the pointer and keyboard path
    <div
      className="flex flex-col gap-3"
      onKeyDown={(e) => {
        if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
          e.preventDefault();
          void run();
        }
      }}
    >
      {dirty && <p className="text-2xs text-fg-subtle">Tests run the deployed code. Deploy to test your edits.</p>}
      <div className="flex items-center gap-2">
        {seg}
        <span className="flex-1" />
        {trigger === "http" && (
          <Button size="sm" variant="ghost" icon={Terminal} onClick={() => void copyText(curl(), "curl command")}>
            Copy as curl
          </Button>
        )}
        <Button size="sm" variant="primary" icon={Play} disabled={!fn.serving} onClick={run}>
          Run
        </Button>
      </div>
      {!fn.serving && <p className="text-xs text-fg-subtle">Deploy the function first; tests call the deployed code.</p>}
      {runner?.streams && trigger === "http" && <p className="text-2xs text-fg-subtle">A test shows the answer once it is complete; at its URL the function streams it.</p>}

      {trigger === "http" && (
        <>
          <div className="flex gap-2">
            <Select aria-label="Method" className="w-28" value={state.method} onChange={(method) => set({ method })} items={methods} />
            <Input aria-label="Path and query" mono className="flex-1" value={state.path} placeholder="/hello?name=kild" onChange={(e) => set({ path: e.target.value })} />
          </div>
          <Field label="Headers" htmlFor="k-fn-headers" hint="One per line: Name: value">
            <Textarea id="k-fn-headers" mono rows={2} value={state.headers} placeholder="Content-Type: application/json" onChange={(e) => set({ headers: e.target.value })} />
          </Field>
          {state.method !== "GET" && state.method !== "HEAD" && (
            <Field label="Body" htmlFor="k-fn-body">
              <Textarea id="k-fn-body" mono rows={4} value={state.body} onChange={(e) => set({ body: e.target.value })} />
            </Field>
          )}
        </>
      )}
      {trigger === "schedule" && (
        <Field label="Schedule" hint="The function gets the event this schedule fires with, now.">
          <Select
            aria-label="Schedule"
            value={state.cron || spec.schedules?.[0]?.cron}
            onChange={(cron) => set({ cron })}
            items={(spec.schedules ?? []).map((s) => ({ value: s.cron, label: s.cron, hint: s.timezone || undefined }))}
          />
        </Field>
      )}
      {trigger === "queue" && (
        <Field label="Messages" htmlFor="k-fn-msgs" hint={msgs.error ?? `A batch of ${msgs.messages.length}, as if it came from ${spec.queues?.[0]?.queue ?? "the queue"}. Nothing is sent to the real queue.`}>
          <Textarea id="k-fn-msgs" mono rows={4} value={state.messages} onChange={(e) => set({ messages: e.target.value })} />
        </Field>
      )}

      <AnimatePresence initial={false} mode="popLayout">
        {result && (
          <motion.div key={result.invocation.id} initial={{ opacity: 0, y: 6, scale: 0.98 }} animate={{ opacity: 1, y: 0, scale: 1 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring}>
            <ResultCard r={result} curl={curl} />
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

const toneCls = { ok: "bg-live/12 text-live", warn: "bg-warning/14 text-warning", error: "bg-danger/14 text-danger" };

function pretty(body: string): string {
  try {
    return JSON.stringify(JSON.parse(body), null, 2);
  } catch {
    return body;
  }
}

function ResultCard({ r, curl }: { r: FunctionTestResult; curl(): string }) {
  const inv = r.invocation;
  const tone = toneOf(inv);
  const body = r.base64 ? `(binary, ${Math.round((r.body.length * 3) / 4)} bytes)` : pretty(r.body);
  const onContextMenu = useContextMenu(() => [
    { kind: "item", label: "Copy body", onSelect: () => void copyText(r.body, "body") },
    { kind: "item", label: "Copy headers", onSelect: () => void copyText(Object.entries(r.headers).map(([k, v]) => `${k}: ${v}`).join("\n"), "headers") },
    { kind: "item", label: "Copy as curl", onSelect: () => void copyText(curl(), "curl command") },
    { kind: "item", label: "Copy invocation ID", onSelect: () => void copyText(inv.id, "invocation ID") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: the body is selectable text and Copy as curl is a button
    <section onContextMenu={onContextMenu} className="rounded-[12px] bg-surface shadow-[0_0_0_1px_var(--color-line)]" aria-label="Result">
      <div className="flex h-9 items-center gap-2 border-b border-line px-3 text-xs">
        <span className={cn("rounded-full px-2 font-mono text-[11px] leading-5 tabular", toneCls[tone])}>{inv.status || "—"}</span>
        <span className="text-fg-muted tabular">{duration(inv.durationMs)}</span>
        <span className="flex-1" />
        <span className="truncate text-2xs text-fg-subtle">{Object.keys(r.headers).length} headers</span>
      </div>
      {inv.error && <p className="border-b border-line px-3 py-2 text-xs text-danger">{inv.error}</p>}
      <pre className="max-h-72 overflow-auto px-3 py-2 font-mono text-[11.5px] leading-[1.55] whitespace-pre-wrap text-fg">{body || <span className="text-fg-subtle">(empty body)</span>}</pre>
      {!!inv.logs?.length && (
        <div className="border-t border-line px-3 py-2">
          <div className="mb-1 text-2xs font-medium text-fg-subtle">Logs</div>
          <pre className="max-h-40 overflow-auto font-mono text-[11px] leading-[1.5] whitespace-pre-wrap text-fg-muted">{inv.logs.join("\n")}</pre>
        </div>
      )}
    </section>
  );
}
