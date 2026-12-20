// The queue's dialogs, opened from menus, the panel and the palette through
// store.ts. Send a test message is a small composer; Purge and Rotate are
// dangerous and confirmed by typing the queue's name (GitHub's repo-delete
// pattern; SQS asks to type "purge"), and say exactly what goes and what
// cannot be undone before the button unlocks.
import { CheckCircle2, Eraser, KeyRound, Send } from "lucide-react";
import { useState, type KeyboardEvent } from "react";
import { useResource } from "@/api/queries";
import { bytes } from "@/lib/format";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { compact, span, typedName } from "./logic";
import { purge, rotate, sendTest } from "./ops";
import { useQueue } from "./queries";
import type { PurgeState, QueueRotation } from "./types";

type ContentType = "application/json" | "text/plain" | "auto";
const SAMPLE = '{\n  "hello": "world"\n}';
const isJson = (s: string) => {
  try {
    JSON.parse(s);
    return true;
  } catch {
    return false;
  }
};

/** ⌘/Ctrl+Enter submits from anywhere in a dialog's form. */
const submitOn = (go: () => void) => (e: KeyboardEvent) => {
  if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
    e.preventDefault();
    go();
  }
};

export function SendDialog({ envId, queueId, open, onClose }: { envId: string; queueId: string; open: boolean; onClose(): void }) {
  const v = useQueue(queueId).data;
  const start = useSetting("ui.queues.send_content_type");
  const [body, setBody] = useState(SAMPLE);
  const [type, setType] = useState<ContentType | null>(null);
  const [group, setGroup] = useState("");
  const [dedup, setDedup] = useState("");
  const [delay, setDelay] = useState("");
  const ct = type ?? start;
  const size = new TextEncoder().encode(body).length;
  const max = v?.settings.maxBytes ?? 0;
  const delaySec = delay.trim() ? Number(delay) : 0;
  const problem =
    ct === "application/json" && !isJson(body)
      ? "Not valid JSON. Fix it, or send it as text/plain."
      : max && size > max
        ? `Bigger than this queue's largest message (${bytes(max)}): it would be refused. Raise Largest message in Settings.`
        : !Number.isFinite(delaySec) || delaySec < 0 || delaySec > 86400
          ? "Delay is in seconds, from 0 to 86400 (a day)."
          : null;
  const go = () => {
    if (problem) return Promise.resolve();
    return sendTest(envId, queueId, {
      body,
      ...(ct === "auto" ? {} : { contentType: ct === "text/plain" ? "text/plain; charset=utf-8" : ct }),
      ...(group.trim() ? { group: group.trim() } : {}),
      ...(dedup.trim() ? { dedupId: dedup.trim() } : {}),
      ...(delaySec ? { delayMs: Math.round(delaySec * 1000) } : {}),
    }).then((ok) => ok && onClose());
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="Send a test message"
      description={`Published to ${v?.name ?? "the queue"} as a service would, through its store. Consumers get it like any other.`}
      footer={
        <>
          <span className="mr-auto font-mono text-2xs text-fg-subtle tabular">
            {bytes(size)}
            {max ? ` / ${bytes(max)}` : ""}
          </span>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" icon={Send} disabled={!!problem} onClick={go}>
            Send
          </Button>
        </>
      }
    >
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- ⌘Enter sends; the Send button does the same */}
      <div className="flex flex-col gap-3" onKeyDown={submitOn(() => void go())}>
        <Field label="Body" htmlFor="q-send-body" error={problem}>
          <Textarea id="q-send-body" mono rows={6} spellCheck={false} value={body} onChange={(e) => setBody(e.target.value)} className="max-h-72" />
        </Field>
        <div className="grid grid-cols-2 gap-3">
          <Field label="Content type">
            <Select<ContentType>
              value={ct}
              onChange={setType}
              items={[
                { value: "application/json", label: "application/json" },
                { value: "text/plain", label: "text/plain" },
                { value: "auto", label: "Auto", hint: "JSON when it parses, else text" },
              ]}
            />
          </Field>
          <Field label="Delay" htmlFor="q-send-delay" hint="Seconds before its first delivery">
            <Input id="q-send-delay" mono inputMode="decimal" placeholder={v?.settings.delayMs ? `${v.settings.delayMs / 1000} (queue default)` : "0"} value={delay} onChange={(e) => setDelay(e.target.value)} />
          </Field>
          <Field label="Group" htmlFor="q-send-group" hint={v?.ordering ? "Messages of one group are delivered in order" : "This store has no ordering groups"}>
            <Input id="q-send-group" mono disabled={!v?.ordering} value={group} onChange={(e) => setGroup(e.target.value)} />
          </Field>
          <Field label="Deduplication id" htmlFor="q-send-dedup" hint={v ? `Repeats within ${span(v.settings.dedupWindowMs)} are dropped` : undefined}>
            <Input id="q-send-dedup" mono value={dedup} onChange={(e) => setDedup(e.target.value)} />
          </Field>
        </div>
      </div>
    </Dialog>
  );
}

const purgeWhat: Record<PurgeState, string> = { ready: "Ready", dead: "Dead letters", "": "Everything" };

export function PurgeDialog({ envId, queueId, open, onClose }: { envId: string; queueId: string; open: boolean; onClose(): void }) {
  const r = useResource(envId, queueId);
  const s = useQueue(queueId).data?.stats;
  const name = r?.name ?? "";
  const [state, setState] = useState<PurgeState>("ready");
  const [typed, setTyped] = useState("");
  const n = !s ? null : state === "ready" ? s.ready : state === "dead" ? s.dead : s.ready + s.inflight + s.dead;
  const ok = typedName(typed, name);
  const close = () => {
    setTyped("");
    onClose();
  };
  const go = () => (ok ? purge(envId, queueId, state, typed.trim()).then((done) => done && close()) : Promise.resolve());
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      size="sm"
      title={`Purge ${name}?`}
      description="Deletes messages for good. It cannot be undone and nothing is kept: only the producers can send them again."
      footer={
        <>
          <Button variant="ghost" onClick={close}>
            Cancel
          </Button>
          <Button variant="danger" icon={Eraser} disabled={!ok} onClick={go}>
            Purge {n === null ? "" : compact(n)}
          </Button>
        </>
      }
    >
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- Enter purges once the name matches; the button does the same */}
      <div className="flex flex-col gap-3" onKeyDown={(e) => e.key === "Enter" && ok && (e.preventDefault(), void go())}>
        <Segmented<PurgeState> aria-label="What to purge" size="sm" value={state} onChange={setState} items={(["ready", "dead", ""] as PurgeState[]).map((v) => ({ value: v, label: purgeWhat[v] }))} />
        <p className="h-10 text-xs text-pretty text-fg-muted">
          {state === "ready"
            ? "Messages waiting for a consumer. In-flight and dead ones stay."
            : state === "dead"
              ? "Messages that failed every delivery attempt. Retry them instead if the bug is fixed."
              : "Every message, in flight ones too: a consumer holding one gets “gone” when it acknowledges."}
        </p>
        <Field label={<>Type <span className="font-mono text-fg">{name}</span> to confirm</>} htmlFor="q-purge-name">
          <Input id="q-purge-name" mono autoComplete="off" spellCheck={false} placeholder={name} value={typed} onChange={(e) => setTyped(e.target.value)} aria-invalid={(!!typed && !name.startsWith(typed.trim())) || undefined} />
        </Field>
      </div>
    </Dialog>
  );
}

export function RotateDialog({ envId, queueId, open, onClose }: { envId: string; queueId: string; open: boolean; onClose(): void }) {
  const r = useResource(envId, queueId);
  const name = r?.name ?? "";
  const [typed, setTyped] = useState("");
  const [redeploy, setRedeploy] = useState(true);
  const [result, setResult] = useState<QueueRotation | null>(null);
  const ok = typedName(typed, name);
  const close = () => {
    setTyped("");
    setResult(null);
    onClose();
  };
  const go = async () => {
    if (!ok) return;
    const out = await rotate(envId, queueId, typed.trim(), redeploy);
    if (out) setResult(out);
  };
  const waiting = result ? result.connected.filter((c) => !result.redeployed.includes(c)) : [];
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      size="sm"
      title={result ? "Tokens rotated" : `Rotate the tokens of ${name}?`}
      description={result ? undefined : "Every QUEUE_TOKEN and QUEUE_PUBLISH_TOKEN of this queue stops working at once (401). Use it when a token leaked."}
      footer={
        result ? (
          <Button variant="primary" onClick={close}>
            Done
          </Button>
        ) : (
          <>
            <Button variant="ghost" onClick={close}>
              Cancel
            </Button>
            <Button variant="danger" icon={KeyRound} disabled={!ok} onClick={go}>
              Rotate tokens
            </Button>
          </>
        )
      }
    >
      {result ? (
        <div className="flex flex-col gap-2 text-xs text-pretty text-fg-muted">
          <p className="flex items-center gap-2 text-fg">
            <CheckCircle2 size={15} className="text-live" aria-hidden />
            Now on token generation <span className="font-mono">{result.generation}</span>.
          </p>
          {result.redeployed.length > 0 && <p>Redeploying with the new token: {result.redeployed.join(", ")}.</p>}
          {waiting.length > 0 && <p className="text-warning">Get 401 until redeployed: {waiting.join(", ")}. Redeploy them from their menu.</p>}
          {!result.connected.length && <p>No service on the canvas references this queue. Clients outside Kild need the new token: copy it in Settings › Connection.</p>}
        </div>
      ) : (
        // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- Enter rotates once the name matches; the button does the same
        <div className="flex flex-col gap-3" onKeyDown={(e) => e.key === "Enter" && ok && (e.preventDefault(), void go())}>
          <div className="flex items-center gap-3 text-xs">
            <Switch id="q-rotate-redeploy" checked={redeploy} onCheckedChange={setRedeploy} />
            <label htmlFor="q-rotate-redeploy" className="text-pretty text-fg-muted">
              Redeploy the services that reference it now, so they get the new token. Off: they get 401 until their next deploy.
            </label>
          </div>
          <Field label={<>Type <span className="font-mono text-fg">{name}</span> to confirm</>} htmlFor="q-rotate-name">
            <Input id="q-rotate-name" mono autoComplete="off" spellCheck={false} placeholder={name} value={typed} onChange={(e) => setTyped(e.target.value)} aria-invalid={(!!typed && !name.startsWith(typed.trim())) || undefined} />
          </Field>
        </div>
      )}
    </Dialog>
  );
}
