// The signing secrets of incoming addresses: once after a save, and again on
// demand. Like the webhooks' secret dialog.
import { Eye, EyeOff, ShieldCheck } from "lucide-react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { CopyButton } from "@/panel/CopyButton";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import type { AutomationSecret } from "./api";
import { closeSecrets, useSecrets } from "./store";

function Line({ label, value, hideable }: { label: string; value: string; hideable?: boolean }) {
  const [shown, setShown] = useState(true);
  return (
    <div className="flex flex-col gap-1">
      <span className="text-2xs text-fg-subtle">{label}</span>
      <div className="flex h-9 items-center gap-1 rounded-sm bg-canvas pr-1 pl-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <code className={cn("min-w-0 flex-1 truncate font-mono text-xs text-fg select-all", !(shown && value) && "tracking-widest text-fg-subtle")}>{shown && value ? value : "•".repeat(32)}</code>
        {hideable && (
          <button
            type="button"
            aria-label={shown ? "Hide the secret" : "Show the secret"}
            onClick={() => setShown(!shown)}
            className="grid size-6 place-items-center rounded-xs text-fg-subtle outline-none k-ring hover:bg-tint/[0.06] hover:text-fg"
          >
            {shown ? <EyeOff size={13} /> : <Eye size={13} />}
          </button>
        )}
        <CopyButton text={value} what={label.toLowerCase()} />
      </div>
    </div>
  );
}

const pair = (s: AutomationSecret) => (
  <div key={s.trigger} className="flex flex-col gap-2">
    <Line label="Address" value={location.origin + s.path} />
    <Line label="Signing secret" value={s.secret} hideable />
  </div>
);

/** wait: another sheet is about to open, and this one belongs above it. */
export function SecretDialog({ wait }: { wait: boolean }) {
  const s = useSecrets();
  if (!s) return null;
  return (
    <Dialog
      open={s.open && !wait}
      onOpenChange={(o) => !o && closeSecrets()}
      title={s.why === "replaced" ? `New secret for “${s.name}”` : s.secrets.length > 1 ? `Addresses of “${s.name}”` : `Address of “${s.name}”`}
      description={
        s.why === "created"
          ? "Give both to whatever should start it. You can show the secret again later from the automation."
          : s.why === "replaced"
            ? "The old secret has stopped working. Put this one where the requests come from."
            : "Keep the secret out of chats, tickets and screenshots."
      }
      footer={
        <Button variant="primary" onClick={closeSecrets}>
          Done
        </Button>
      }
    >
      <div className="flex flex-col gap-4">
        {s.secrets.map(pair)}
        <p className="flex items-start gap-1.5 text-2xs text-pretty text-fg-subtle">
          <ShieldCheck size={12} aria-hidden className="mt-0.5 shrink-0 text-live" />
          Sign each request with any Standard Webhooks library. Whoever has the secret can start this automation and spend its budget.
        </p>
      </div>
    </Dialog>
  );
}
