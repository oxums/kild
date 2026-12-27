// /join#<token>: what a guest sees (D402). Public. First a card that says who
// invites, into what and for how long; nothing is spent until its button is
// pressed, so a chat preview or a mail scanner that opens the link harms
// nobody (Stytch, "Protected email magic links"). Then the terminal fills the
// tab: the card's own little terminal grows into it.
import { useQuery } from "@tanstack/react-query";
import { Ban, CheckCheck, Link2Off, RotateCcw, TimerOff, TriangleAlert, UserRoundX, UsersRound, type LucideIcon } from "lucide-react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { sessionQuery } from "@/api/queries";
import { durationWords } from "@/access/logic";
import { ErrorNote } from "@/envs/parts";
import { CopyButton } from "@/panel/CopyButton";
import { AuthCard, AuthLayout } from "@/screens/AuthLayout";
import { AutoHeight, InlineSignIn, Notice, SignedInAs, Swap } from "@/screens/authorize-parts";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { Disclosure } from "@/ui/disclosure";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { termShareApi, type TerminalInvite } from "./api";
import { GuestTerminal } from "./GuestTerminal";
import { freshHeld, hold, takeLink, type Held } from "./held";
import { commandOf, installCommands, linkOf } from "./logic";
import "./join.css";

export function JoinPage() {
  const [held, setHeld] = useState(takeLink);
  /** Where the card's little terminal was, for the full one to grow out of. */
  const [from, setFrom] = useState<DOMRect>();
  useEffect(() => {
    // Another link pasted into this tab changes only what is after the #: no reload happens.
    const on = () => location.hash.length > 1 && setHeld(takeLink());
    window.addEventListener("hashchange", on);
    return () => window.removeEventListener("hashchange", on);
  }, []);

  if (held && held !== "bad" && held.session)
    return <GuestTerminal key={held.session.sessionToken} joined={held.session} token={held.token} from={from} onAgain={() => (setFrom(undefined), setHeld(hold(freshHeld(held.token))))} />;
  return (
    <Invite
      key={held && held !== "bad" ? held.token : "none"}
      held={held}
      onJoined={(h, rect) => {
        setFrom(rect);
        setHeld(hold(h));
      }}
    />
  );
}

/** Icons for links that are over, by the server's code. */
const OVER: Record<string, LucideIcon> = { terminal_link_expired: TimerOff, terminal_link_used: CheckCheck, terminal_link_revoked: Ban, terminal_link_blocked: Ban };

function Invite({ held, onJoined }: { held: Held | "bad" | null; onJoined(h: Held, from?: DOMRect): void }) {
  const session = useQuery({ ...sessionQuery, retry: false });
  const me = session.data ?? null;
  const link = held === "bad" ? null : held;
  // Asked again for whoever is signed in now: a link for a workspace names its service to members only.
  // Reloaded between the click and its answer: the same attempt asks again, which gives the shell that is waiting and costs no use.
  const rejoin = useQuery({
    queryKey: ["termshare", "rejoin", link?.attempt],
    queryFn: async () => {
      const rest = { ...link!, joining: undefined };
      try {
        onJoined({ ...rest, session: await termShareApi.join({ token: rest.token, attempt: rest.attempt }) });
        return true;
      } catch {
        hold(rest);
        return false; // the page below says why
      }
    },
    enabled: !!link?.joining,
    retry: false,
    staleTime: Infinity,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
  const look = useQuery({
    queryKey: ["termshare", "look", link?.token, me?.user.id],
    queryFn: () => termShareApi.look(link!.token),
    enabled: !!link && !session.isPending && (!link.joining || rejoin.data === false),
    retry: false,
    staleTime: Infinity,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
  useEffect(() => {
    document.title = "Shared terminal · Kild";
  }, []);

  let view: { key: string; node: ReactNode };
  if (!link)
    view = {
      key: "bad",
      node: (
        <Notice
          icon={Link2Off}
          tone="warn"
          title={held === "bad" ? "This link is incomplete" : "There is no invitation in this link"}
          body={`${held === "bad" ? "What comes after the # is cut short or damaged." : "The part after the # is missing, and it is what lets you in."} Chats and mail programs sometimes break long links: copy the whole link again and open it here.`}
        />
      ),
    };
  else if (look.isError) view = { key: "error", node: <Closed error={look.error} retry={() => look.refetch()} /> };
  else if (!look.data) view = { key: "loading", node: <ReadySkeleton /> };
  else if (look.data.state === "sign_in")
    view = {
      key: "signin",
      node: <InlineSignIn id="join-signin" icon={UsersRound} title="Sign in to open this terminal" subtitle="The link is for members of a workspace. Sign in with your Kild account and you go on right here." redirect="/join" />,
    };
  else if (look.data.state === "not_member")
    view = {
      key: "stranger",
      node: <Notice icon={UserRoundX} tone="warn" title="This link is for members of another workspace" body={`You are signed in as ${look.data.signedInAs ?? "somebody"}, who is not in the workspace this terminal belongs to. Sign out below and use the right account, or ask whoever sent the link to invite you, or to make a link for everyone.`} />,
    };
  else view = { key: "ready", node: <Ready invite={look.data} held={link} onJoined={onJoined} onOver={() => look.refetch()} /> };

  return (
    <AuthLayout wide footer={me && look.data?.audience === "workspace" ? <SignedInAs me={me} /> : undefined}>
      <AuthCard>
        <AutoHeight>
          <Swap k={view.key}>{view.node}</Swap>
        </AutoHeight>
      </AuthCard>
    </AuthLayout>
  );
}

function Closed({ error, retry }: { error: unknown; retry(): Promise<unknown> }) {
  const e = error instanceof ApiError ? error : null;
  const over = !!e?.code && (e.code in OVER || e.code === "terminal_link_unknown");
  return (
    <Notice
      icon={(e?.code && OVER[e.code]) || (over ? Link2Off : TriangleAlert)}
      tone={over ? "muted" : "danger"}
      title={e?.message ?? "Couldn't read the link"}
      body={e?.detail ?? errText(error)}
      action={
        over ? undefined : (
          <Button size="sm" icon={RotateCcw} onClick={retry}>
            Try again
          </Button>
        )
      }
    />
  );
}

/** As tall as the invitation, so the card does not grow when it arrives. */
function ReadySkeleton() {
  return (
    <div aria-busy>
      <Skeleton className="mb-5 h-[104px] w-full rounded-lg" />
      <Skeleton className="h-12 w-3/4 sm:h-6" />
      <div className="mt-1.5 flex h-[60px] flex-col justify-evenly">
        <Skeleton className="h-3.5 w-full" />
        <Skeleton className="h-3.5 w-11/12" />
        <Skeleton className="h-3.5 w-3/5" />
      </div>
      <Skeleton className="mt-5 h-9 w-full" />
      <Skeleton className="mt-4 h-4 w-44" />
    </div>
  );
}

function Ready({ invite: i, held, onJoined, onOver }: { invite: TerminalInvite; held: Held; onJoined(h: Held, from?: DOMRect): void; onOver(): void }) {
  const [error, setError] = useState<string | null>(null);
  const screen = useRef<HTMLDivElement>(null);
  const open = async () => {
    setError(null);
    const rest = { ...held, joining: undefined };
    hold({ ...rest, joining: true });
    try {
      const session = await termShareApi.join({ token: held.token, attempt: held.attempt });
      onJoined({ ...rest, session }, screen.current?.getBoundingClientRect());
    } catch (e) {
      hold(rest);
      // Used up or withdrawn while the card was open: the card turns into the page that says so.
      if (e instanceof ApiError && (e.code === "sign_in" || e.code === "not_member" || e.code?.startsWith("terminal_link_"))) onOver();
      else setError(errText(e));
    }
  };
  return (
    <div className="flex flex-col">
      <div ref={screen} aria-hidden className="mb-5 flex h-[104px] [contain:inline-size] items-end overflow-hidden rounded-lg bg-bg px-4 py-3.5 font-mono text-[13px] text-fg-subtle shadow-[inset_0_0_0_1px_var(--color-line)]">
        <span className="min-w-0 truncate">{i.service}</span>
        <span className="pl-1.5 text-live">$</span>
        <span className="k-caret mb-[calc((1lh-1.15em)/2)] ml-2 h-[1.15em] w-[0.55em] shrink-0 bg-accent" />
      </div>
      <h2 className="font-display text-lg leading-6 font-semibold tracking-normal text-balance [overflow-wrap:anywhere] text-fg">{i.maker} invites you into a terminal</h2>
      <p className="mt-1.5 text-[13px] text-pretty text-fg-muted">
        It is a shell inside <span className="font-medium [overflow-wrap:anywhere] text-fg">{i.service}</span>. What you do there happens on the running service. Your session lasts {durationWords(i.sessionSeconds ?? 0)}, counted from when you open it.
      </p>
      {error && (
        <div className="mt-3">
          <ErrorNote text={error} />
        </div>
      )}
      <Button size="lg" variant="primary" className="mt-5 w-full" onClick={open} autoFocus>
        Open terminal
      </Button>
      <div className="mt-4">
        <Disclosure label="Use your own terminal instead">
          <OwnTerminal token={held.token} />
        </Disclosure>
      </div>
    </div>
  );
}

const onWindows = typeof navigator !== "undefined" && /Win/.test(navigator.platform || navigator.userAgent);

function OwnTerminal({ token }: { token: string }) {
  const [os, setOs] = useState<"unix" | "windows">(onWindows ? "windows" : "unix");
  return (
    <div className="flex flex-col gap-3 pt-1 text-fg-muted">
      <div className="flex flex-col gap-1.5">
        <span>With the Kild CLI, this link opens there too. It asks for the link when you leave it out, which keeps it out of the shell's history.</span>
        <Command text={commandOf(linkOf(`/join#${token}`))} what="the command" />
      </div>
      <div className="flex flex-col gap-1.5">
        <span className="flex flex-wrap items-center justify-between gap-2">
          No Kild CLI yet? Install it:
          <Segmented
            size="sm"
            aria-label="Your system"
            value={os}
            onChange={setOs}
            items={[
              { value: "unix", label: "macOS, Linux" },
              { value: "windows", label: "Windows" },
            ]}
          />
        </span>
        <Command text={installCommands[os]} what="the install command" />
        <span className="text-2xs text-fg-subtle">{os === "windows" ? "In PowerShell." : "On a Mac it needs Apple silicon."} Plain ssh does not work with this link.</span>
      </div>
    </div>
  );
}

function Command({ text, what }: { text: string; what: string }) {
  return (
    <div className="flex items-start gap-1 rounded-sm bg-surface-2 py-1.5 pr-1 pl-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <code className="min-w-0 flex-1 pt-0.5 font-mono text-2xs break-all text-fg select-all">{text}</code>
      <CopyButton text={text} what={what} />
    </div>
  );
}
