// Triggers and limits of a function, edited into the draft (Deploy applies
// them): HTTP (public or members only, with both URLs), schedules (cron, time
// zone, missed firings, the next firing), queue consumers (with each queue's
// depth, redrive and purge), limits and permissions, and telemetry (D130).
// A compiled component (f/wasm) has no handlers by name and no kild object:
// its texts say what it gets instead, and options it would ignore are left out.
import { CalendarClock, Globe, Inbox, Plus, RotateCw, Send, Shield, Trash2, Undo2, Waypoints } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { queryClient } from "@/app/queryClient";
import { explainCron } from "@/forms/cron";
import { useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Field, Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { functionsApi, type FnConsumer, type FnSchedule, type FunctionRunnerView, type FunctionView, type QueueView, type Spec } from "./api";
import { queueNameError, takesComponent } from "./logic";
import { qkf, useQueues } from "./queries";

interface Props {
  envId: string;
  fn: FunctionView;
  spec: Spec;
  setSpec(s: Spec): void;
  runner: FunctionRunnerView | undefined;
}

export function ConfigPanel({ envId, fn, spec, setSpec, runner }: Props) {
  const schedules = spec.schedules ?? [];
  const queues = spec.queues ?? [];
  const setSchedule = (i: number, p: Partial<FnSchedule>) => setSpec({ ...spec, schedules: schedules.map((s, k) => (k === i ? { ...s, ...p } : s)) });
  const setQueue = (i: number, p: Partial<FnConsumer>) => setSpec({ ...spec, queues: queues.map((q, k) => (k === i ? { ...q, ...p } : q)) });
  const component = takesComponent(runner, spec, fn.code);
  // One with the typed exports of kild:function gets a call instead of an HTTP POST.
  const typed = (kind: string) => !!fn.exports?.includes(kind);
  const origin = location.origin;
  const num = (v: string) => (v.trim() === "" ? undefined : Math.max(0, Math.floor(Number(v)) || 0));
  const list = (v: string) => v.split(",").map((x) => x.trim()).filter(Boolean);

  return (
    <div className="flex flex-col gap-5">
      <Section icon={Globe} title="HTTP">
        <label htmlFor="k-fn-public" className="flex items-center gap-3 text-xs text-fg">
          <Switch id="k-fn-public" checked={!!spec.http?.public} onCheckedChange={(v) => setSpec({ ...spec, http: { ...spec.http, public: v } })} aria-label="Public" />
          <span className="flex-1">
            Anyone can call it
            <span className="block text-2xs text-fg-subtle">Off: only signed-in members and API tokens that may deploy.</span>
          </span>
        </label>
        <UrlRow label="Public" url={`${origin}${fn.publicPath}`} off={!fn.spec.http?.public && "Turn on public and deploy"} />
        <UrlRow label="Members" url={`${origin}${fn.invokePath}`} />
      </Section>

      <Section
        icon={CalendarClock}
        title="Schedules"
        action={
          <Button size="xs" variant="ghost" icon={Plus} onClick={() => setSpec({ ...spec, schedules: [...schedules, { cron: "*/15 * * * *" }] })}>
            Add
          </Button>
        }
      >
        {!schedules.length && (
          <p className="text-xs text-fg-subtle">
            {component && !typed("schedule") ? "No schedules. Add one and the component gets an HTTP POST on it, with x-kild-trigger: schedule and the event in its ce- headers." : "No schedules. Add one and the function's scheduled() handler runs on it."}
          </p>
        )}
        <AnimatedList>
          {schedules.map((s, i) => {
            const e = explainCron(s.cron);
            const next = fn.schedules?.find((x) => x.cron === s.cron && (x.timezone ?? "") === (s.timezone ?? ""))?.next;
            return (
              <Item key={i}>
                <div className="flex items-start gap-2">
                  <Field className="flex-1" label="Cron" hint={e.ok ? e.text : s.cron.startsWith("@") ? "A descriptor: @hourly, @daily, @every 5m…" : e.text}>
                    <Input mono value={s.cron} onChange={(ev) => setSchedule(i, { cron: ev.target.value })} />
                  </Field>
                  <Field className="w-36" label="Time zone" hint={next ? `Next ${new Date(next).toLocaleString()}` : "Empty: the server's"}>
                    <Input value={s.timezone ?? ""} placeholder="UTC" onChange={(ev) => setSchedule(i, { timezone: ev.target.value || undefined })} />
                  </Field>
                  <Field className="w-32" label="If missed">
                    <Select
                      aria-label="Missed firings"
                      value={s.missed ?? "skip"}
                      onChange={(v) => setSchedule(i, { missed: v })}
                      items={[
                        { value: "skip", label: "Skip", description: "A firing missed while Kild was down is dropped" },
                        { value: "once", label: "Run once", description: "It runs once when Kild is back" },
                      ]}
                    />
                  </Field>
                  <IconButton className="mt-6" label="Remove schedule" icon={Trash2} size="icon-sm" onClick={() => setSpec({ ...spec, schedules: schedules.filter((_, k) => k !== i) })} />
                </div>
              </Item>
            );
          })}
        </AnimatedList>
      </Section>

      <Section
        icon={Inbox}
        title="Queues"
        action={
          <Button size="xs" variant="ghost" icon={Plus} onClick={() => setSpec({ ...spec, queues: [...queues, { queue: freeQueue(queues) }] })}>
            Add
          </Button>
        }
      >
        {!queues.length && (
          <p className="text-xs text-fg-subtle">
            No queues. Add one and {component && !typed("queue") ? "the component gets its messages in batches as an HTTP POST with x-kild-trigger: queue" : "the function's queue() handler gets its messages in batches"}, retried until it succeeds or they go dead.
          </p>
        )}
        <AnimatedList>
          {queues.map((q, i) => (
            <Item key={i}>
              <QueueRow envId={envId} q={q} onChange={(p) => setQueue(i, p)} onRemove={() => setSpec({ ...spec, queues: queues.filter((_, k) => k !== i) })} />
            </Item>
          ))}
        </AnimatedList>
      </Section>

      <Section icon={Shield} title="Limits and permissions">
        <div className="grid grid-cols-3 gap-2">
          <Field label="Timeout" hint={`ms; empty: the ${component ? "runner" : "server"}'s`}>
            <Input type="number" min={0} value={spec.limits?.timeoutMs ?? ""} placeholder="Default" onChange={(e) => setSpec({ ...spec, limits: { ...spec.limits, timeoutMs: num(e.target.value) } })} />
          </Field>
          <Field label="Memory" hint="MB; empty: the runner's">
            <Input type="number" min={0} value={spec.limits?.memoryMb ?? ""} placeholder="Default" onChange={(e) => setSpec({ ...spec, limits: { ...spec.limits, memoryMb: num(e.target.value) } })} />
          </Field>
          <Field label="Concurrency" hint={component ? "At once; empty: the runner's" : "At once; empty: no cap"}>
            <Input type="number" min={0} value={spec.limits?.concurrency ?? ""} placeholder={component ? "Default" : "No cap"} onChange={(e) => setSpec({ ...spec, limits: { ...spec.limits, concurrency: num(e.target.value) } })} />
          </Field>
        </div>
        {component && runner?.fuel && (
          <Field label="Fuel" hint="WebAssembly instructions per call; empty: the runner's. Stops runaway work at the same point on every server, but counting makes the function slower.">
            <Input type="number" min={0} value={spec.limits?.fuel ?? ""} placeholder="Not counted" onChange={(e) => setSpec({ ...spec, limits: { ...spec.limits, fuel: num(e.target.value) } })} />
          </Field>
        )}
        {component && runner?.reuse && (
          <label htmlFor="k-fn-reuse" className="flex items-center gap-3 text-xs text-fg">
            <Switch id="k-fn-reuse" checked={!!spec.limits?.reuse} onCheckedChange={(v) => setSpec({ ...spec, limits: { ...spec.limits, reuse: v || undefined } })} aria-label="Reuse a warm instance" />
            <span className="flex-1">
              Reuse a warm instance
              <span className="block text-2xs text-fg-subtle">Faster, but memory from one request is visible to the next. Off: every call starts fresh.</span>
            </span>
          </label>
        )}
        {runner && !runner.permissions ? (
          <p className="text-xs text-fg-subtle">{runner.name} runs each function in its own container: the project's egress policy decides where it may connect.</p>
        ) : (
          <>
            <Field label="Hosts it may reach" hint="Comma-separated host or host:port; * for any. Empty: the runner's default. Always within the project's egress policy.">
              <Input mono value={(spec.permissions?.net ?? []).join(", ")} placeholder="api.stripe.com, *.example.com" onChange={(e) => setSpec({ ...spec, permissions: { ...spec.permissions, net: list(e.target.value) } })} />
            </Field>
            {/* A component only ever sees its own variables, so a list of extra ones would do nothing. */}
            {!component && (
              <Field label="Extra variables it may read" hint="Its own variables are always readable.">
                <Input mono value={(spec.permissions?.env ?? []).join(", ")} onChange={(e) => setSpec({ ...spec, permissions: { ...spec.permissions, env: list(e.target.value) } })} />
              </Field>
            )}
          </>
        )}
      </Section>

      <Section icon={Waypoints} title="Telemetry">
        <TelemetryRows spec={spec} setSpec={setSpec} component={component} />
      </Section>
    </div>
  );
}

// Unset fields follow functions.telemetry.* (on, every trace kept), so the
// switches show those defaults until changed.
function TelemetryRows({ spec, setSpec, component }: { spec: Spec; setSpec(s: Spec): void; component: boolean }) {
  const t = spec.telemetry ?? {};
  const on = t.enabled ?? true;
  const set = (p: Partial<NonNullable<Spec["telemetry"]>>) => setSpec({ ...spec, telemetry: { ...t, ...p } });
  const pct = t.sampleRatio === undefined ? "" : String(Math.round(t.sampleRatio * 1000) / 10);
  return (
    <>
      <label htmlFor="k-fn-tel" className="flex items-center gap-3 text-xs text-fg">
        <Switch id="k-fn-tel" checked={on} onCheckedChange={(v) => set({ enabled: v })} aria-label="Telemetry" />
        <span className="flex-1">
          Trace requests and tag logs
          <span className="block text-2xs text-fg-subtle">
            {component ? "Every call becomes a span, and the lines the component prints link to it." : "Every call, fetch and kild.trace() becomes a span; kild.log lines link to it. No import needed."}
          </span>
        </span>
      </label>
      <div className={`grid grid-cols-4 items-start gap-2 transition-opacity ${on ? "" : "pointer-events-none opacity-50"}`} aria-disabled={!on}>
        {/* The margin puts the switches on the line of the input, which has a title above it. */}
        {(["traces", "logs", "metrics"] as const).map((k) => (
          <label key={k} className="mt-5.5 flex h-8 items-center gap-2 text-xs capitalize text-fg">
            <Switch checked={t[k] ?? true} onCheckedChange={(v) => set({ [k]: v })} aria-label={`Send ${k}`} disabled={!on} />
            {k}
          </label>
        ))}
        <Field label="Kept" hint="% of traces; empty: the server's">
          <Input
            type="number"
            min={0}
            max={100}
            step={1}
            value={pct}
            placeholder="100"
            disabled={!on}
            onChange={(e) => {
              const v = e.target.value.trim();
              set({ sampleRatio: v === "" ? undefined : Math.min(100, Math.max(0, Number(v) || 0)) / 100 });
            }}
          />
        </Field>
      </div>
    </>
  );
}

function freeQueue(qs: readonly FnConsumer[]): string {
  for (let i = 1; ; i++) {
    const n = i === 1 ? "jobs" : `jobs-${i}`;
    if (!qs.some((q) => q.queue === n)) return n;
  }
}

function Section({ icon: I, title, action, children }: { icon: typeof Globe; title: string; action?: ReactNode; children: ReactNode }) {
  return (
    <section aria-label={title} className="flex flex-col gap-2.5">
      <h3 className="flex h-6 items-center gap-1.5 text-xs font-medium text-fg">
        <I size={13} aria-hidden className="text-fg-muted" />
        {title}
        <span className="flex-1" />
        {action}
      </h3>
      {children}
    </section>
  );
}

function AnimatedList({ children }: { children: ReactNode }) {
  return (
    <div className="flex flex-col gap-2">
      <AnimatePresence initial={false}>{children}</AnimatePresence>
    </div>
  );
}

function Item({ children }: { children: ReactNode }) {
  const spring = useSpring("bouncy");
  return (
    <motion.div layout initial={{ opacity: 0, scale: 0.97 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.97 }} transition={spring} className="rounded-[10px] bg-surface p-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      {children}
    </motion.div>
  );
}

function UrlRow({ label, url, off }: { label: string; url: string; off?: string | false }) {
  return (
    <div className="flex h-7 items-center gap-2 text-xs">
      <span className="w-16 shrink-0 text-fg-subtle">{label}</span>
      <code className="min-w-0 flex-1 truncate font-mono text-[11px] text-fg-muted" title={off || url}>
        {off ? <span className="text-fg-faint">{off}</span> : url}
      </code>
      {!off && <CopyButton text={url} what={`${label.toLowerCase()} URL`} />}
    </div>
  );
}

function QueueRow({ envId, q, onChange, onRemove }: { envId: string; q: FnConsumer; onChange(p: Partial<FnConsumer>): void; onRemove(): void }) {
  const { data, refetch } = useQueues(envId);
  const stats: QueueView | undefined = data?.find((x) => x.name === q.queue);
  const err = queueNameError(q.queue);
  const refresh = () => void queryClient.invalidateQueries({ queryKey: qkf.queues(envId) });
  const send = () =>
    functionsApi.send(envId, q.queue, [{ hello: "world", at: new Date().toISOString() }]).then(
      () => (toast({ title: `Sent a test message to ${q.queue}`, tone: "success" }), refresh()),
      (e) => toast({ title: "Couldn't send", description: errorText(e), tone: "danger" }),
    );
  const redrive = () =>
    functionsApi.redrive(envId, q.queue).then(
      (r) => (toast({ title: `Moved ${r.count} dead messages back to ${q.queue}`, tone: "success" }), refresh()),
      (e) => toast({ title: "Couldn't redrive", description: errorText(e), tone: "danger" }),
    );
  const purge = async (state: "ready" | "dead") => {
    if (!(await confirm({ title: `Delete every ${state} message in ${q.queue}?`, body: "They are gone for good; nothing processes them.", confirmLabel: "Delete", danger: true, typeToConfirm: q.queue }))) return;
    await functionsApi.purge(envId, q.queue, state).then(
      (r) => (toast({ title: `Deleted ${r.count} messages`, tone: "success" }), refresh()),
      (e) => toast({ title: "Couldn't purge", description: errorText(e), tone: "danger" }),
    );
  };
  const onContextMenu = useContextMenu(() => [
    { kind: "item", label: "Send a test message", icon: Send, disabled: err ? "Fix the queue name first" : false, onSelect: () => void send() },
    { kind: "item", label: "Move dead messages back", icon: Undo2, disabled: stats?.dead ? false : "No dead messages", onSelect: () => void redrive() },
    { kind: "item", label: "Refresh counts", icon: RotateCw, onSelect: () => void refetch() },
    { kind: "separator" },
    { kind: "item", label: "Purge ready messages…", icon: Trash2, danger: true, disabled: stats?.ready ? false : "Nothing waiting", onSelect: () => void purge("ready") },
    { kind: "item", label: "Purge dead messages…", icon: Trash2, danger: true, disabled: stats?.dead ? false : "No dead messages", onSelect: () => void purge("dead") },
  ]);
  return (
    <div onContextMenu={onContextMenu} className="flex flex-col gap-2">
      <div className="flex items-start gap-2">
        <Field className="flex-1" label="Queue" hint={err ? undefined : "In this environment; it is created on the first message."} error={err}>
          <Input mono value={q.queue} onChange={(e) => onChange({ queue: e.target.value.toLowerCase() })} />
        </Field>
        <Field className="w-28" label="Batch" hint="Empty: the server's">
          <Input type="number" min={1} value={q.batchSize ?? ""} onChange={(e) => onChange({ batchSize: e.target.value ? Math.max(1, Math.floor(Number(e.target.value)) || 1) : undefined })} />
        </Field>
        <IconButton className="mt-6" label="Remove consumer" icon={Trash2} size="icon-sm" onClick={onRemove} />
      </div>
      <div className="flex h-6 items-center gap-3 text-2xs text-fg-subtle tabular">
        <span>{stats?.ready ?? 0} ready</span>
        <span>{stats?.inflight ?? 0} in flight</span>
        <span>{stats?.delayed ?? 0} delayed</span>
        <span className={stats?.dead ? "text-danger" : undefined}>{stats?.dead ?? 0} dead</span>
        <span className="flex-1" />
        <Button size="xs" variant="ghost" icon={Send} disabled={!!err} onClick={send}>
          Send test
        </Button>
        <Button size="xs" variant="ghost" icon={Undo2} disabled={!stats?.dead} onClick={redrive}>
          Redrive
        </Button>
      </div>
    </div>
  );
}
