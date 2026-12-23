// What the approval page (tokens/CliAuthorizePage) says when another Kild asks
// for its Instances page: from where, and three things it may do. Updating is
// off until you tick it: it is the only one that changes anything here.
import { useIsAdmin } from "@/nodes/queries";
import { Switch } from "@/ui/switch";
import { CONSENT } from "./logic";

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
