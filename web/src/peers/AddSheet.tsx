// Add an instance, then sign in to it. Two steps in one sheet: its address, and
// a code that the other instance shows as well (RFC 8628). The code is large on
// both sides because comparing it is what stops a forged request
// (draft-ietf-oauth-cross-device-security 6.1). Signing in again opens at step two.
import { useQuery } from "@tanstack/react-query";
import { ArrowRight, Check, ExternalLink, Plus } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useEffectEvent, useRef, useState } from "react";
import { queryClient } from "@/app/queryClient";
import { useNow } from "@/backups/parts";
import { Problem } from "@/data/parts";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { SettingText } from "@/settings/SettingLink";
import { countdown } from "@/tokens/logic";
import { useOpenKey } from "@/traces/parts";
import { Button, buttonVariants } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { useDebounced } from "@/screens/doctor-parts";
import { Field, Input } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerFill } from "@/ui/spinners";
import { peersApi, type PeerLinking, type PeerView } from "./api";
import { askAgain, forgetToken, pk, putPeer, readList } from "./queries";

/** view: sign in to this one; without it the sheet starts with an address. */
export function AddSheet({ open, view, onClose }: { open: boolean; view?: PeerView; onClose(): void }) {
  const key = useOpenKey(open);
  const [added, setAdded] = useState<{ key: number | string; v: PeerView }>();
  const [last, setLast] = useState(view);
  if (open && view !== last) setLast(view);
  const mine = added?.key === key ? added.v : undefined;
  const v = mine ?? last;
  const again = !mine && !!v?.access.as;
  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={v ? `Sign in to ${v.peer.name}` : "Add an instance"}
      description={v ? (again ? "This replaces the access you have there now." : "You see there what your own account may see. Nobody else gets your access.") : "Another Kild of yours: see how it is doing, watch it and update it."}
    >
      <Step k={v ? "sign-in" : "address"}>
        {v ? <SignIn key={`${key}-${v.peer.id}`} v={v} live={open} onClose={onClose} onAnother={mine ? () => setAdded(undefined) : undefined} /> : <Address key={String(key)} onAdded={(x) => setAdded({ key, v: x })} />}
      </Step>
    </Sheet>
  );
}

function Step({ k, children }: { k: string; children: React.ReactNode }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const x = reduce ? 0 : 24;
  return (
    <AnimatePresence initial={false} mode="popLayout">
      <motion.div key={k} initial={{ opacity: 0, x }} animate={{ opacity: 1, x: 0 }} exit={{ opacity: 0, x: -x }} transition={spring}>
        {children}
      </motion.div>
    </AnimatePresence>
  );
}

function Address({ onAdded }: { onAdded(v: PeerView): void }) {
  const [address, setAddress] = useState("");
  const [name, setName] = useState("");
  const [error, setError] = useState<unknown>();
  const input = useRef<HTMLInputElement>(null);
  useEffect(() => input.current?.focus(), []);
  // Looked at while you type, once it could be an address.
  const typed = address.trim();
  const settled = useDebounced(typed, useSetting("peers.look.debounce") as number);
  const could = settled === typed && /[.:].+|^localhost/.test(typed);
  const look = useQuery({ queryKey: ["peers-look", settled], queryFn: () => peersApi.look(settled), enabled: could, retry: false, staleTime: 30_000 });
  const found = could ? look.data : undefined;
  const problem = error ?? (could ? look.error : undefined);
  const add = async () => {
    if (!address.trim()) return input.current?.focus();
    setError(undefined);
    try {
      const v = await peersApi.add(address.trim(), name.trim() || undefined);
      putPeer(v);
      onAdded(v);
    } catch (e) {
      setError(e);
      input.current?.focus();
    }
  };
  return (
    <form
      className="flex flex-col gap-3"
      onSubmit={(e) => {
        e.preventDefault();
        void add();
      }}
    >
      <Field label="Address" htmlFor="k-peer-address" hint={found ? <span className="text-live">Kild {found.version} answers there</span> : could && look.isFetching ? "Looking…" : "Where you open its dashboard."}>
        <Input id="k-peer-address" ref={input} mono type="text" inputMode="url" placeholder="https://kild.example.com" value={address} maxLength={500} spellCheck={false} autoComplete="off" autoCapitalize="none" onChange={(e) => (setAddress(e.target.value), setError(undefined))} />
      </Field>
      <Field label="Name (optional)" htmlFor="k-peer-label" hint="On this page only. Empty: what it calls itself, once you are signed in there.">
        <Input id="k-peer-label" value={name} maxLength={60} autoComplete="off" onChange={(e) => setName(e.target.value)} />
      </Field>
      <Button variant="primary" className="self-start" icon={Plus} onClick={add}>
        Add it
      </Button>
      <button type="submit" hidden aria-label="Add it" />
      {/* Below the button: an error moves nothing. */}
      {!!problem && <Problem error={problem} />}
    </form>
  );
}

const over = (l?: PeerLinking) => l && l.state !== "waiting";

function SignIn({ v, live, onClose, onAnother }: { v: PeerView; live: boolean; onClose(): void; onAnother?: () => void }) {
  const id = v.peer.id;
  const [error, setError] = useState<unknown>();
  const [started, setStarted] = useState(false);
  const poll = useSetting("ui.tokens.cli_poll");
  const q = useQuery({
    queryKey: pk.link(id),
    queryFn: () => peersApi.linking(id),
    enabled: started && live,
    retry: false,
    refetchInterval: (x) => (over(x.state.data) ? false : Math.max(500, poll as number)),
  });
  const start = async () => {
    queryClient.removeQueries({ queryKey: pk.link(id) });
    try {
      queryClient.setQueryData(pk.link(id), await peersApi.link(id));
      setStarted(true);
    } catch (e) {
      setError(e);
    }
  };
  const again = () => {
    setError(undefined);
    setStarted(false);
    void start();
  };
  const begin = useEffectEvent(start);
  // oxlint-disable-next-line react/set-state-in-effect -- it sets state only once the server has answered
  useEffect(() => void begin(), []);
  const l = started ? q.data : undefined;
  const state = l?.state;
  useEffect(() => {
    if (state !== "done") return;
    forgetToken(id);
    void readList().then(() => askAgain(id));
  }, [state, id]);
  const now = useNow(1000);

  if (error) return <Problem error={error} onRetry={again} />;
  if (state === "done") return <Done name={v.peer.name} onClose={onClose} onAnother={onAnother} />;
  if (over(l)) {
    const text = state === "denied" ? "It was denied over there, so nothing changed." : state === "expired" ? "The code ran out before anybody allowed it over there." : l?.problem || "This server forgot the sign-in, most likely because it restarted. Nothing changed: get a new code.";
    return (
      <div className="flex flex-col items-start gap-3">
        <p role="alert" className="text-pretty text-fg">
          <SettingText text={text} />
        </p>
        <Button variant="primary" onClick={again}>
          Get a new code
        </Button>
      </div>
    );
  }
  return (
    <div className="flex flex-col gap-4">
      <div className="flex h-24 flex-col items-center justify-center gap-1 rounded-lg bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line)]">
        {l ? <span className="font-mono text-[28px] leading-9 font-semibold tracking-[0.18em] text-fg select-all">{l.code}</span> : <Skeleton className="h-9 w-52 rounded-md" />}
        <span className="tabular text-xs text-fg-muted">{l?.expiresAt ? `The code runs out ${countdown(l.expiresAt, now)}` : "Asking for a code"}</span>
      </div>
      <ol className="flex list-decimal flex-col gap-1.5 pl-5 text-xs text-pretty text-fg-muted">
        <li>Open {v.peer.name} and sign in with your own account there.</li>
        <li>
          Check that it shows <span className="font-mono text-fg">{l?.code ?? "the same code"}</span>, and choose what this page may do there.
        </li>
        <li>Choose Approve there, and come back here.</li>
      </ol>
      <div className="flex items-center gap-3">
        <a
          href={l?.url}
          target="_blank"
          rel="noreferrer noopener"
          aria-disabled={!l || undefined}
          className={buttonVariants({ variant: "primary", className: l ? "" : "pointer-events-none opacity-45" })}
        >
          <ExternalLink size={16} aria-hidden /> Open {v.peer.name}
        </a>
        <span aria-live="polite" className="inline-flex items-center gap-1.5 text-xs text-fg-subtle">
          <SpinnerFill size={13} /> Waiting for you there
        </span>
      </div>
    </div>
  );
}

function Done({ name, onClose, onAnother }: { name: string; onClose(): void; onAnother?: () => void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <div className="flex flex-col items-center gap-2 py-6 text-center">
      <motion.span initial={{ scale: reduce ? 1 : 0.4, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} transition={spring} className="grid size-11 place-items-center rounded-full bg-live/15 text-live">
        <Check size={22} strokeWidth={2.4} />
      </motion.span>
      <h2 aria-live="polite" className="text-base font-medium text-fg">
        You are signed in to {name}
      </h2>
      <p className="max-w-80 text-xs text-pretty text-fg-muted">Its card shows how it is doing. Turn on Watch from here in its menu to be told when it is silent.</p>
      <div className="mt-2 flex gap-2">
        {onAnother && (
          <Button icon={Plus} onClick={onAnother}>
            Add another
          </Button>
        )}
        <Button variant="primary" iconRight={ArrowRight} onClick={onClose}>
          See it
        </Button>
      </div>
    </div>
  );
}
