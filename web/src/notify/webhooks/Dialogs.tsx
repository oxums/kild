// The signing-secret dialog (after create, rotate or reveal) and the pause
// dialog with an optional reason. Both are driven by ./store so menus, the
// palette and buttons open the same ones.
import { useQueryClient } from "@tanstack/react-query";
import { Eye, EyeOff, ShieldCheck } from "lucide-react";
import { useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Input } from "@/ui/input";
import { Code, CopyButton } from "./parts";
import { pauseWebhook } from "./queries";
import { setHookUi, useHookUi, type SecretShown } from "./store";
import type { Webhook } from "./types";

/** Keeps the last value rendered while a dialog animates out. */
function useLast<T>(v: T | null): T | null {
  const [last, setLast] = useState<T | null>(v);
  if (v && v !== last) setLast(v);
  return v ?? last;
}

const VERIFY = (secret: string) => `// npm i standardwebhooks
import { Webhook } from "standardwebhooks";
const wh = new Webhook("${secret.slice(0, 12)}…");
// rawBody: the exact bytes received, headers: the request headers
const event = wh.verify(rawBody, headers); // throws when the signature is wrong`;

function SecretLine({ label, value }: { label: string; value: string }) {
  const [shown, setShown] = useState(true);
  return (
    <div className="flex flex-col gap-1">
      <span className="text-2xs text-fg-subtle">{label}</span>
      <div className="flex h-9 items-center gap-1 rounded-sm bg-canvas pr-1 pl-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <code className={cn("min-w-0 flex-1 truncate font-mono text-xs text-fg select-all", !shown && "tracking-widest text-fg-subtle")}>{shown ? value : "•".repeat(32)}</code>
        <button
          type="button"
          aria-label={shown ? "Hide" : "Show"}
          onClick={() => setShown((s) => !s)}
          className="grid size-6 place-items-center rounded-xs text-fg-subtle outline-none k-ring hover:bg-white/[0.06] hover:text-fg"
        >
          {shown ? <EyeOff size={13} /> : <Eye size={13} />}
        </button>
        <CopyButton text={value} label="Copy secret" />
      </div>
    </div>
  );
}

export function SecretDialog() {
  const cur = useHookUi((s) => s.secret);
  const s = useLast<SecretShown>(cur);
  if (!s) return null;
  const until = s.previousExpires ? new Date(s.previousExpires).toLocaleString() : null;
  return (
    <Dialog
      open={!!cur}
      onOpenChange={(o) => !o && setHookUi({ secret: null })}
      title={s.title}
      description={
        s.why === "created"
          ? "Copy the signing secret now and put it in your receiver. Managers can show it again later from the webhook's menu."
          : s.why === "rotated"
            ? `Both secrets sign every delivery${until ? ` until ${until}` : " for the overlap window"} (two signatures in webhook-signature). Switch your receiver to the new one before then.`
            : "Keep it out of chats, tickets and screenshots: anyone with it can forge deliveries."
      }
      footer={
        <Button variant="primary" onClick={() => setHookUi({ secret: null })}>
          Done
        </Button>
      }
    >
      <div className="flex flex-col gap-3">
        <SecretLine label={s.why === "rotated" ? "New secret" : "Signing secret"} value={s.secret} />
        {s.previous && <SecretLine label={`Previous secret${until ? `, still signing until ${until}` : ""}`} value={s.previous} />}
        <div className="flex flex-col gap-1">
          <span className="flex items-center gap-1.5 text-2xs text-fg-subtle">
            <ShieldCheck size={12} className="text-live" /> Verify deliveries with any Standard Webhooks library, or <code className="font-mono">kild webhooks verify</code>
          </span>
          <Code text={VERIFY(s.secret)} json={false} maxH="max-h-40" />
        </div>
      </div>
    </Dialog>
  );
}

const REASONS = ["Receiver maintenance", "Moving the receiver", "Too noisy"];

export function PauseDialog() {
  const qc = useQueryClient();
  const cur = useHookUi((s) => s.pausing);
  const w = useLast<Webhook>(cur);
  const [reason, setReason] = useState("");
  const inputRef = useRef<HTMLInputElement>(null);
  if (!w) return null;
  const close = () => {
    setHookUi({ pausing: null });
    setReason("");
  };
  const submit = async () => {
    if (await pauseWebhook(qc, w, reason)) close();
  };
  return (
    <Dialog
      open={!!cur}
      onOpenChange={(o) => !o && close()}
      title={`Pause “${w.name}”?`}
      description="No new deliveries go out and scheduled retries fail as paused. Send test still works. Resume, then Resend failed, to catch up."
      size="sm"
      initialFocus={inputRef}
      footer={
        <>
          <Button variant="ghost" onClick={close}>
            Cancel
          </Button>
          <Button variant="primary" onClick={submit}>
            Pause
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <label htmlFor="wh-pause" className="text-xs font-medium text-fg-muted">
          Reason <span className="font-normal text-fg-subtle">(optional, shown on the webhook)</span>
        </label>
        <Input id="wh-pause" ref={inputRef} value={reason} maxLength={500} placeholder="Receiver maintenance until 14:00" onChange={(e) => setReason(e.target.value)} />
        <div className="flex flex-wrap gap-1.5">
          {REASONS.map((r) => (
            <button
              key={r}
              type="button"
              onClick={() => setReason(r)}
              className="h-6 rounded-full bg-surface-2 px-2.5 text-xs text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] outline-none k-ring transition-[color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:text-fg active:scale-[0.96]"
            >
              {r}
            </button>
          ))}
        </div>
      </form>
    </Dialog>
  );
}
