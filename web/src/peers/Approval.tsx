// What the approval page (tokens/CliAuthorizePage) says when another Kild asks
// for its Instances page: from where, and three things it may do. Updating is
// off until you tick it: it is the only one that changes anything here.
//
// Anybody can start a sign-in here in the name of your own Kild, or pass one on
// that you started for another instance (RFC 8628 5.4), and a code that is the
// same on both sides shows neither. So this browser asks the Kild it is said to
// come from, and there is nothing to allow when that one did not start it.
import { useQuery } from "@tanstack/react-query";
import { Check, ShieldAlert } from "lucide-react";
import { useIsAdmin } from "@/nodes/queries";
import { Notice } from "@/screens/authorize-parts";
import type { DeviceRequest } from "@/tokens/types";
import { SpinnerFill } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { remoteApi } from "./api";
import { CONSENT } from "./logic";

export type Started = "asking" | "yes" | "no" | "elsewhere" | "unknown";

/** Whether the Kild that a sign-in names started it, and for this address. Of a CLI's: yes. */
export function useStarted(d?: DeviceRequest): Started {
  const elsewhere = !!d?.peerOrigin && d.peerAddress !== location.origin;
  const on = !!d?.peerOrigin && !elsewhere && d.state === "pending";
  const q = useQuery({ queryKey: ["peers-started", d?.peerOrigin, d?.userCode], queryFn: () => remoteApi.started(d!.peerOrigin!, d!.userCode), enabled: on, retry: false, meta: { asks: true } });
  if (elsewhere) return "elsewhere";
  if (!on) return "yes";
  return q.isError ? "unknown" : q.isPending ? "asking" : q.data ? "yes" : "no";
}

/** Under the code: two lines from the start, so the answer moves nothing. */
export function StartedLine({ started }: { started: Started }) {
  return (
    <span aria-live="polite" className="flex min-h-8 items-center gap-1.5 text-xs text-pretty text-fg-muted">
      {started === "asking" ? <SpinnerFill size={13} /> : started === "yes" ? <Check size={13} className="shrink-0" aria-hidden /> : <ShieldAlert size={13} className="shrink-0 text-warning" aria-hidden />}
      {started === "asking" ? "Asking that Kild whether it started this" : started === "yes" ? "That Kild is waiting for this code" : "Your browser cannot ask that Kild. Check that its page, or your terminal, shows this code."}
    </span>
  );
}

export function NotStarted({ d, action }: { d: DeviceRequest; action: React.ReactNode }) {
  const elsewhere = d.peerAddress !== location.origin;
  return (
    <Notice
      icon={ShieldAlert}
      tone="danger"
      title={elsewhere ? "This sign-in is for another address" : "That Kild did not start this"}
      body={
        elsewhere
          ? `It was started on ${d.peerOrigin} for ${d.peerAddress}, and this is ${location.origin}. If both are this Kild, deny it, add this address on that page and sign in from there. If not, that instance passed it on to get in here with your account: deny it, and look at that server before you trust it again.`
          : `${d.peerOrigin} does not wait for this code. Either you started another sign-in there since, or somebody uses its name to get in here with your account. Deny it. If it was you, start it there again.`
      }
      action={action}
    />
  );
}

export function PeerFrom({ origin }: { origin: string }) {
  return (
    <>
      <dt className="text-fg-subtle">Page of</dt>
      <dd className="font-mono break-all text-fg">{origin}</dd>
    </>
  );
}

/** Seeing its state is what the page is for, so that one always goes. */
export const peerScopes = (ticks: string[]) => CONSENT.filter((c, i) => i === 0 || ticks.includes(c.scope)).map((c) => c.scope as string);

export function PeerAccessTicks({ ticks, onChange }: { ticks: string[]; onChange(t: string[]): void }) {
  const admin = useIsAdmin();
  return (
    <fieldset className="flex flex-col gap-2.5">
      <legend className="mb-2 text-xs text-fg-subtle">That page may</legend>
      {CONSENT.map((c, i) => {
        const off = i === 0 || (c.scope === "instance:update" && !admin);
        const id = `k-may-${i}`;
        return (
          <div key={c.scope} className="flex items-start gap-3">
            <Switch id={id} aria-label={c.label} checked={i === 0 || ticks.includes(c.scope)} disabled={off} onCheckedChange={(on) => onChange(on ? [...ticks, c.scope] : ticks.filter((t) => t !== c.scope))} />
            <label htmlFor={id} className="min-w-0 flex-1 leading-4">
              <span className="block text-[13px] text-fg">{c.label}</span>
              <span className="text-2xs text-pretty text-fg-subtle">{c.scope === "instance:update" && admin === false ? "Only admins of this instance can allow this." : c.hint}</span>
            </label>
          </div>
        );
      })}
    </fieldset>
  );
}
