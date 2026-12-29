// How a machine connects: over TCP or through the dashboard's own HTTPS address,
// as somebody picked (D426, D429). The form that asks for an address of this
// server, which "Add a node" has too, and the section on the machine's own page.
//
// Research: cloudflared keeps the protocol a person picked "no matter what";
// Junos "commit confirmed" and "netplan try" go back by themselves when the new
// way does not work, so a change needs no question first.
import { TriangleAlert } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { ApiError } from "@/api/api";
import { useKeepFocus } from "@/fixes/keep-focus";
import { Reveal } from "@/forms/widgets/common";
import { SettingLink, SettingText } from "@/settings/SettingLink";
import { errText } from "@/traces/http";
import { Button, useBusy } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { SwapLabel } from "@/ui/swap-label";
import { Switch } from "@/ui/switch";
import type { Listener, Node, OwnAddress, Via } from "./api";
import { asksAddress, builds, sentence, WAYS } from "./logic";
import * as ops from "./ops";

const KIND: Record<OwnAddress["kind"], string> = { lan: "LAN", tailscale: "Tailscale", public: "Public" };

/** TCP takes an address of this server that the other machine reaches directly, and only a person knows which one that is. This server's own are one click. */
export function AddressForm({ why, own, submit, onSubmit, onCancel, focus, away }: { why?: string; own: readonly OwnAddress[]; submit: string; onSubmit(server: string, keep: boolean): Promise<unknown>; onCancel?(): void; /** Somebody just opened it. */ focus?: boolean; /** The machine cannot try the address now, so it is not kept for others. */ away?: boolean }) {
  const [typed, setTyped] = useState("");
  const [keep, setKeep] = useState(false);
  const [error, setError] = useState("");
  const { busy, spinning, track } = useBusy();
  const field = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (focus) field.current?.focus();
  }, [focus]);
  const server = typed.trim();
  const send = () => {
    if (busy || !server) return;
    setError("");
    track(onSubmit(server, keep && !away)).catch((e: unknown) => setError(errText(e)));
  };
  return (
    <form className="flex flex-col gap-2.5" onSubmit={(e) => (e.preventDefault(), send())}>
      <p className="text-xs text-pretty text-fg-muted">{why && `${sentence(why)} `}Name an address of this server that the other machine reaches directly.</p>
      <div className="flex flex-col gap-1.5">
        <Field error={error} hint="Its IP in the network both machines are in, its Tailscale address, or its public IP.">
          <Input ref={field} aria-label="Address of this server" aria-invalid={!!error} value={typed} onChange={(e) => (setTyped(e.target.value), setError(""))} placeholder="192.168.1.5" maxLength={300} mono spellCheck={false} autoComplete="off" />
        </Field>
        {own.length > 0 && (
          <fieldset aria-label="This server's own addresses" className="flex min-w-0 flex-wrap gap-1.5">
            {own.map((a) => (
              <Button key={a.address} size="xs" aria-pressed={server === a.address} className="aria-pressed:shadow-[0_0_0_1px_var(--color-accent)]" onClick={() => (setTyped(a.address), setError(""), field.current?.focus())}>
                <span className="text-fg-subtle">{KIND[a.kind]}</span>
                <span className="font-mono text-[11.5px]">{a.address}</span>
              </Button>
            ))}
          </fieldset>
        )}
      </div>
      {!away && (
        <div className="flex items-center gap-2.5 text-xs text-fg-muted">
          {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the switch is inside */}
          <label className="flex items-center gap-2.5">
            <Switch checked={keep} onCheckedChange={setKeep} aria-label="Use it for the next nodes too" />
            Use it for the next nodes too
          </label>
          <SettingLink k="cluster.advertise" />
        </div>
      )}
      <div className="flex gap-2">
        <Button type="submit" variant="primary" pending={spinning} disabled={!server}>
          {submit}
        </Button>
        {onCancel && (
          <Button variant="ghost" onClick={onCancel}>
            Cancel
          </Button>
        )}
      </div>
    </form>
  );
}

/** How it connects, and the other way. The machine tries that first: one that does not work changes nothing, and says why here. */
export function Connection({ n, listener }: { n: Node; listener: Listener }) {
  const via = n.via ?? "tcp";
  const asks = asksAddress(listener, n);
  const [open, setOpen] = useState(false);
  const [failed, setFailed] = useState("");
  const off = n.blocked ? n.blocked.switches : n.stale;
  const keep = useKeepFocus(open ? "open" : via, off);
  const change = async (to: Via, at?: { server: string; keep: boolean }) => {
    setFailed("");
    try {
      await ops.setVia(n, to, at, () => !!keep.ref.current);
      setOpen(false);
    } catch (e) {
      if (at) throw e; // the form says it
      if (e instanceof ApiError && e.code === "address_needed") setOpen(true);
      else setFailed(errText(e));
    }
  };
  return (
    <div {...keep} tabIndex={-1} className="rounded-lg bg-surface-2 px-3.5 py-3 outline-none">
      <div data-phase={via} className="flex h-6 items-center gap-2">
        <p className="min-w-0 flex-1 text-[13px] font-medium text-fg">
          <SwapLabel active={via} align="justify-items-start" items={{ tcp: WAYS.tcp.title, http: WAYS.http.title }} />
        </p>
        {via === "tcp" && (
          <Button size="xs" variant="ghost" disabled={off} aria-expanded={open} onClick={() => setOpen(!open)}>
            Another address…
          </Button>
        )}
        {/* Its own per way: whoever pressed it goes on at the first button there is then, not at the one that takes it back. */}
        <Button key={via} size="xs" disabled={off} onClick={() => (via === "http" && asks ? setOpen(!open) : change(via === "tcp" ? "http" : "tcp"))}>
          {via === "tcp" ? "Use HTTP instead" : asks ? "Use TCP…" : "Use TCP"}
        </Button>
      </div>
      <p className="mt-0.5 text-xs text-pretty text-fg-muted select-text">
        {WAYS[via].text}.{via === "tcp" ? n.direct && ` It tries ${n.direct} first.` : builds(n) && " TCP is faster for builds."}
      </p>
      <Reveal show={!!failed}>
        <p role="alert" className="flex items-start gap-2 pt-2.5 text-xs text-pretty text-fg select-text">
          <TriangleAlert size={13} aria-hidden className="mt-0.5 shrink-0 text-warning" />
          <span className="min-w-0 break-words">
            <SettingText text={sentence(failed)} />
          </span>
        </p>
      </Reveal>
      {/* Room for the focus rings, which are drawn around what is inside. */}
      <div className="-mx-1">
        <Reveal show={open}>
          <div className="px-1 pt-3 pb-1">
            <AddressForm focus away={n.stale} why={via === "http" ? listener.ways.find((w) => w.via === "tcp")?.problem : undefined} own={listener.own} submit="Use this address" onSubmit={(server, keep) => change("tcp", { server, keep })} onCancel={() => setOpen(false)} />
          </div>
        </Reveal>
      </div>
    </div>
  );
}
