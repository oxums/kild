// "Let people sign in there": a setup code for one other instance, where one of
// its admins enters it. It works once and for that instance only. What replaces
// something that works is said first; otherwise the code is there at once.
import { Check, ExternalLink, TimerOff, Users } from "lucide-react";
import { useEffect, useEffectEvent, useRef, useState, type Ref } from "react";
import { queryClient } from "@/app/queryClient";
import { useNow } from "@/backups/parts";
import { Problem } from "@/data/parts";
import { CopyButton } from "@/panel/CopyButton";
import { AutoHeight, CheckBurst, Notice, Swap } from "@/screens/authorize-parts";
import { useSetting } from "@/settings/store";
import { CopyPill } from "@/tokens/parts";
import { useOpenKey } from "@/traces/parts";
import { Button, buttonVariants } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerFill } from "@/ui/spinners";
import type { PeerView } from "../api";
import { useQuery } from "@tanstack/react-query";
import { signInApi, type IssuerOffer, type IssuerView } from "./api";
import { left } from "./logic";
import { putIssuer, readIssuer, sk } from "./queries";

export function OfferSheet({ view, onPeople, onClose }: { view?: PeerView; onPeople(v: PeerView): void; onClose(): void }) {
  const [last, setLast] = useState(view); // stays drawn while the sheet closes
  if (view && view !== last) setLast(view);
  const key = useOpenKey(!!view);
  const first = useRef<HTMLButtonElement>(null);
  const name = last?.peer.name ?? "";
  return (
    <Sheet open={!!view} onOpenChange={(o) => !o && onClose()} title={`Let people sign in on ${name}`} description="With the account they have here. What they may do there stays as it is." initialFocus={first}>
      {last && <Body key={key} v={last} live={!!view} first={first} onPeople={() => onPeople(last)} onClose={onClose} />}
    </Sheet>
  );
}

function Body({ v, live, first, onPeople, onClose }: { v: PeerView; live: boolean; first: Ref<HTMLButtonElement>; onPeople(): void; onClose(): void }) {
  // before: since when its last code worked. Another time there means that somebody entered this one.
  const [offer, setOffer] = useState<IssuerOffer & { before?: string }>();
  const [error, setError] = useState<unknown>();
  const now = useNow(1000);
  const poll = useSetting("ui.tokens.cli_poll") as number;
  // Events bring it at once; asking as well is for a page whose socket is away.
  const issuer = useQuery({ queryKey: sk.issuer, queryFn: () => signInApi.issuer(), enabled: live, retry: false, refetchInterval: offer && live ? Math.max(500, poll) : false });
  const c = issuer.data?.clients.find((x) => x.peerId === v.peer.id);
  const waits = c?.offerUntil ? left(c.offerUntil, now) : "";
  const make = async () => {
    setError(undefined);
    try {
      if (!queryClient.getQueryData<IssuerView>(sk.issuer)?.enabled) putIssuer(await signInApi.issue(true));
      const got = await signInApi.offer(v.peer.id);
      const seen = await readIssuer();
      setOffer({ ...got, before: seen.clients.find((x) => x.peerId === v.peer.id)?.since });
    } catch (e) {
      setError(e);
    }
  };
  // Nothing to say first: straight to the code.
  const plain = issuer.data?.enabled && !waits && c?.state !== "on";
  const begin = useEffectEvent(make);
  const ready = !!issuer.data;
  useEffect(() => {
    // oxlint-disable-next-line react/set-state-in-effect -- it sets state only once the server has answered
    if (ready && plain && !offer) void begin();
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once, when the page knows how it stands
  }, [ready]);

  const step = error || (issuer.isError && !issuer.data) ? "error" : !offer ? (ready && !plain ? "first" : "wait") : c?.since && c.since !== offer.before ? "done" : left(offer.expiresAt, now) ? "code" : "over";
  return (
    <AutoHeight>
      <Swap k={step}>
        {step === "error" ? (
          <Problem error={error ?? issuer.error} onRetry={error ? make : () => issuer.refetch()} />
        ) : step === "first" ? (
          <div className="flex flex-col items-start gap-3">
            <p className="text-xs text-pretty text-fg-muted">
              {!issuer.data?.enabled
                ? "This makes this instance the main one. It signs people in on the instances you make a setup code for, and nowhere else."
                : waits
                  ? `A setup code waits there and works for ${waits}. A new one makes it worthless.`
                  : `People sign in on ${v.peer.name} already. It needs a new setup code after a restore from a backup, or when it cut this one off. Until the new one is entered, everything goes on working.`}
            </p>
            <Button ref={first} variant="primary" onClick={make}>
              {issuer.data?.enabled ? "Make a new setup code" : "Switch it on and make a setup code"}
            </Button>
          </div>
        ) : step === "wait" ? (
          <div className="flex flex-col gap-3" aria-busy>
            <Skeleton className="h-11 w-full rounded-md" />
            <Skeleton className="h-4 w-64" />
          </div>
        ) : step === "done" ? (
          <div className="flex flex-col items-center gap-2 py-6 text-center">
            <CheckBurst />
            <h2 aria-live="polite" className="text-base font-medium text-pretty text-fg">
              People sign in on {v.peer.name} with their account here
            </h2>
            <p className="max-w-80 text-xs text-pretty text-fg-muted">The first time, everybody enters the password they have there once.</p>
            <div className="mt-2 flex flex-wrap justify-center gap-2">
              <Button icon={Users} onClick={onPeople}>
                Who may sign in
              </Button>
              <Button variant="primary" icon={Check} onClick={onClose}>
                Done
              </Button>
            </div>
          </div>
        ) : step === "over" ? (
          <Notice icon={TimerOff} title="The setup code ran out" body="Nobody entered it in time, so nothing changed." action={<Button onClick={make}>Make a new one</Button>} />
        ) : (
          <Code v={v} o={offer!} now={now} />
        )}
      </Swap>
    </AutoHeight>
  );
}

function Code({ v, o, now }: { v: PeerView; o: IssuerOffer; now: number }) {
  return (
    <div className="flex flex-col gap-4">
      <div>
        <div className="flex items-center gap-2 rounded-md bg-bg/70 p-1.5 pl-3 shadow-[0_0_0_1px_var(--color-line-strong)]">
          <code className="min-w-0 flex-1 truncate font-mono text-[12.5px] text-fg select-all">{o.code}</code>
          <CopyPill text={o.code} what="setup code" primary />
        </div>
        <div className="mt-1.5 flex items-center justify-between gap-2 text-2xs text-fg-subtle">
          <span className="tabular">
            Works once, on {v.peer.name} only, for {left(o.expiresAt, now)}
          </span>
          <CopyButton text={o.command} what="the command for a terminal over there" label="As a command" />
        </div>
      </div>
      <ol className="flex list-decimal flex-col gap-1.5 pl-5 text-xs text-pretty text-fg-muted">
        <li>Copy the setup code.</li>
        <li>Open {v.peer.name} as one of its admins. The page that asks for the code opens by itself.</li>
        <li>Paste it there, read what it says, and choose Allow.</li>
      </ol>
      <div className="flex flex-wrap items-center gap-3">
        <a href={o.page} target="_blank" rel="noreferrer noopener" className={buttonVariants({ variant: "secondary" })}>
          <ExternalLink size={16} aria-hidden /> Open {v.peer.name}
        </a>
        <span aria-live="polite" className="inline-flex items-center gap-1.5 text-xs text-fg-subtle">
          <SpinnerFill size={13} /> Waiting for the code to be entered there
        </span>
      </div>
    </div>
  );
}
