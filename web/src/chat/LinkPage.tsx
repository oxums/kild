// /chat/link?token=…: the browser half of the chat link command (D209), in the style of
// the CLI's device approval page (D180, tokens/CliAuthorizePage). Signed out it
// signs in inline (password or SSO, which returns here with the token); then
// it shows which chat account asks (platform, name, id, server or workspace)
// next to the Kild account it would act as, the link's countdown, and Cancel /
// Link with equal weight. Opening the page binds nothing: only Link does, and
// only to the signed-in user (edge case 17).
//
// Research it follows: RFC 8628 3.3 (tell the person what they are approving,
// approve or deny) and 5.4 (remote phishing: say to approve only what you
// started yourself); RFC 10027, the cross-device BCP (show the requesting
// context, keep the window short); GitHub's device activation page (who asks,
// which account it binds to, one clear confirm).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Ban, Clock, KeyRound, Link2, MessagesSquare, ShieldOff, TriangleAlert, Users } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import { qk, sessionQuery } from "@/api/queries";
import type { Session } from "@/api/types";
import { chatLinkRoute } from "@/app/router";
import { ErrorNote } from "@/envs/parts";
import { cn } from "@/lib/cn";
import { errorText } from "@/panel/ops";
import { AuthCard, AuthLayout } from "@/screens/AuthLayout";
import { AutoHeight, CheckBurst, InlineSignIn, Loading, Notice, Rich, SignedInAs, Swap } from "@/screens/authorize-parts";
import { problemOf } from "@/screens/fields";
import { Button } from "@/ui/button";
import { Tip } from "@/ui/tooltip";
import { chatApi, chatKey, refreshChat, type ChatIdentity, type ChatLinkView } from "./api";
import { chatCommand, clock, linkErrorKind, platformLabel, teamWord } from "./logic";
import { PlatformIcon } from "./parts";

export function ChatLinkPage() {
  const { token } = chatLinkRoute.useSearch();
  const session = useQuery({ ...sessionQuery, retry: false });
  const me = session.data ?? null;

  let view: { key: string; node: ReactNode };
  if (!token)
    view = {
      key: "none",
      node: <Notice icon={MessagesSquare} title="Open the link from chat" body={`This page links your Discord or Slack account. Run ${chatCommand("link")} there and open the one-time link the bot sends you; only you can see it.`} />,
    };
  else if (session.isPending) view = { key: "loading", node: <Loading /> };
  else if (!me)
    view = {
      key: "signin",
      node: (
        <InlineSignIn
          id="chat-signin"
          icon={MessagesSquare}
          title="Sign in to link your chat account"
          subtitle="Then you'll check which Discord or Slack account asks, and confirm."
          redirect={`/chat/link?token=${encodeURIComponent(token)}`}
        />
      ),
    };
  else view = { key: "link", node: <LinkStep token={token} me={me} /> };

  return (
    <AuthLayout wide footer={me ? <SignedInAs me={me} /> : <a href="/signin" className="text-fg-muted underline-offset-2 hover:text-fg hover:underline">Go to sign in</a>}>
      <AuthCard>
        <AutoHeight>
          <Swap k={view.key}>{view.node}</Swap>
        </AutoHeight>
      </AuthCard>
    </AuthLayout>
  );
}

/** Now, every `ms` while `on`: the link's own countdown. */
function useTick(ms: number, on: boolean) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!on) return;
    const t = setInterval(() => setNow(Date.now()), ms);
    return () => clearInterval(t);
  }, [ms, on]);
  return now;
}

function LinkStep({ token, me }: { token: string; me: Session }) {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: chatKey.link(token), queryFn: () => chatApi.viewLink(token), retry: false, refetchOnWindowFocus: false });
  const [linked, setLinked] = useState<ChatIdentity | null>(null);
  const [cancelled, setCancelled] = useState(false);
  // A final answer from confirm (gone, taken…) replaces the page; anything else shows under the buttons.
  const [final, setFinal] = useState<unknown>(null);
  const [inline, setInline] = useState<unknown>(null);
  const now = useTick(1000, !!q.data && !linked && !final);

  const link = async () => {
    setInline(null);
    try {
      setLinked(await chatApi.confirmLink(token));
      void refreshChat();
    } catch (err) {
      const k = linkErrorKind(err);
      if (k === "signin") qc.setQueryData(qk.session, null);
      else if (k === "other") setInline(err);
      else setFinal(err);
    }
  };

  let view: { key: string; node: ReactNode };
  if (linked) view = { key: "linked", node: <Linked l={linked} me={me} prefix={q.data?.commandPrefix} /> };
  else if (final) view = { key: "final", node: <LinkError err={final} platform={q.data?.platform} prefix={q.data?.commandPrefix} /> };
  else if (q.isPending) view = { key: "loading", node: <Loading /> };
  else if (q.isError) view = { key: "error", node: <LinkError err={q.error} /> };
  else if (Date.parse(q.data.expiresAt) <= now) view = { key: "expired", node: <Gone prefix={q.data.commandPrefix} /> };
  else if (cancelled)
    view = {
      key: "cancelled",
      node: (
        <Notice
          icon={Ban}
          title="Nothing was linked"
          body={`You can close this tab. The link stops working on its own in ${clock(q.data.expiresAt, now)}. If you didn't run ${chatCommand("link", q.data.commandPrefix)} yourself, someone may be trying to act as you: ignore the link.`}
          action={
            <Button size="sm" onClick={() => setCancelled(false)}>
              Go back
            </Button>
          }
        />
      ),
    };
  else view = { key: "confirm", node: <Confirm v={q.data} me={me} now={now} error={inline} onLink={link} onCancel={() => setCancelled(true)} /> };
  return <Swap k={view.key}>{view.node}</Swap>;
}

function Confirm({ v, me, now, error, onLink, onCancel }: { v: ChatLinkView; me: Session; now: number; error: unknown; onLink: () => Promise<void>; onCancel: () => void }) {
  const platform = platformLabel(v.platform);
  const left = Date.parse(v.expiresAt) - now;
  return (
    <div className="flex flex-col">
      <div className="mb-4 flex items-start gap-3">
        <span className="grid size-9 shrink-0 place-items-center rounded-md bg-surface-3">
          <PlatformIcon platform={v.platform} size={18} />
        </span>
        <div className="min-w-0">
          <h2 className="text-base font-medium text-pretty text-fg">
            Link this {platform} account to your Kild account {me.user.name}?
          </h2>
          <p className="mt-0.5 text-[13px] text-pretty text-fg-muted">Commands it runs in chat will act as you, with your permissions, and show in the audit log as you.</p>
        </div>
      </div>

      {/* Who asks, and who it becomes: side by side so the binding reads at a glance. */}
      <div className="mb-4 grid grid-cols-[minmax(0,1fr)_auto_minmax(0,1fr)] items-center gap-2">
        <Party
          icon={<PlatformIcon platform={v.platform} size={16} />}
          kind={`${platform} account`}
          name={v.chatUserName}
          sub={v.teamName ? `in ${v.teamName}` : `id ${v.chatUserId}`}
          tip={`${platform} user id ${v.chatUserId}${v.teamName ? `, ${teamWord(v.platform)} ${v.teamName}` : ""}`}
        />
        <span className="grid size-7 place-items-center rounded-full bg-surface-2 text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)]" aria-hidden>
          <Link2 size={13} />
        </span>
        <Party icon={<KeyRound size={15} className="text-fg-muted" aria-hidden />} kind="Kild account" name={me.user.name} sub={me.user.email} tip={me.user.email} />
      </div>

      <dl className="mb-3 grid grid-cols-[88px_minmax(0,1fr)] gap-x-3 gap-y-1.5 text-xs">
        {v.teamName && (
          <>
            <dt className="text-fg-subtle">{teamWord(v.platform) === "workspace" ? "Workspace" : "Server"}</dt>
            <dd className="truncate text-fg-muted">{v.teamName}</dd>
          </>
        )}
        <dt className="text-fg-subtle">{platform} id</dt>
        <dd className="truncate font-mono text-fg-muted select-all">{v.chatUserId}</dd>
        <dt className="text-fg-subtle">Link expires</dt>
        <dd className="text-fg-muted">
          <Tip content={new Date(v.expiresAt).toLocaleString()}>
            <span className={cn("font-mono tabular transition-colors duration-300", left < 60_000 && "text-warning")}>in {clock(v.expiresAt, now)}</span>
          </Tip>
        </dd>
      </dl>

      <AnimatePresence initial={false}>
        {!!error && (
          <motion.div initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} className="overflow-hidden">
            <div className="mb-3">
              <ErrorNote text={errorText(error)} />
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      <p className="mb-3 flex items-center gap-1.5 text-xs text-fg">
        <TriangleAlert size={13} className="shrink-0 text-warning" aria-hidden />
        <span>
          Only link if you just ran <Rich text={chatCommand("link", v.commandPrefix)} /> yourself.
        </span>
      </p>
      {/* Cancel weighs as much as Link (cross-device BCP); neither changes width while busy. */}
      <div className="grid grid-cols-2 gap-2">
        <Button size="lg" icon={Ban} onClick={onCancel}>
          Cancel
        </Button>
        <Button size="lg" variant="primary" icon={Link2} onClick={onLink}>
          Link account
        </Button>
      </div>
    </div>
  );
}

function Party({ icon, kind, name, sub, tip }: { icon: ReactNode; kind: string; name: string; sub: string; tip: string }) {
  return (
    <Tip content={tip}>
      <div className="flex min-w-0 flex-col gap-0.5 rounded-lg bg-surface-2 px-3 py-2.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <span className="flex items-center gap-1.5 text-2xs text-fg-subtle">
          {icon}
          {kind}
        </span>
        <span className="truncate text-[15px] font-medium text-fg">{name}</span>
        <span className="truncate text-2xs text-fg-subtle">{sub}</span>
      </div>
    </Tip>
  );
}

function Gone({ prefix }: { prefix?: string }) {
  return (
    <Notice
      icon={Clock}
      title="This link expired or was already used"
      body={`Each link works once and only for a few minutes, so a leaked one is useless. Run ${chatCommand("link", prefix)} in chat again for a new one.`}
    />
  );
}

function LinkError({ err, platform, prefix }: { err: unknown; platform?: string; prefix?: string }) {
  const p = problemOf(err);
  switch (linkErrorKind(err)) {
    case "gone":
      return <Gone prefix={prefix} />;
    case "taken":
      return (
        <Notice
          icon={Users}
          tone="warn"
          title={`That ${platform ? platformLabel(platform) : "chat"} account is linked to someone else`}
          body={p.detail ?? `One chat account links to one Kild account. Its owner runs ${chatCommand("unlink", prefix)} in chat first, or an admin unlinks it in Settings › Chat.`}
        />
      );
    case "session":
      return <Notice icon={KeyRound} title={p.title} body={p.detail ?? "Open the link from chat in the browser where you're signed in to Kild."} />;
    case "off":
      return <Notice icon={ShieldOff} tone="warn" title={p.title} body={p.detail ?? "Chat operations aren't available on this server. Ask an admin."} />;
    default:
      return <Notice icon={TriangleAlert} tone="danger" title={p.title} body={p.detail ?? "Reload the page to try again."} />;
  }
}

function Linked({ l, me, prefix }: { l: ChatIdentity; me: Session; prefix?: string }) {
  return (
    <div className="flex flex-col items-center gap-2 py-2 text-center">
      <CheckBurst />
      <h2 className="text-base font-medium text-fg" aria-live="polite">
        Linked. You can close this tab.
      </h2>
      <p className="text-[13px] text-pretty text-fg-muted">
        <span className="text-fg">{l.chatUserName}</span>
        {l.teamName ? ` in ${l.teamName}` : ""} now runs Kild as <span className="text-fg">{me.user.name}</span>. Try <Rich text={chatCommand("status", prefix)} />. Unlink any time with <Rich text={chatCommand("unlink", prefix)} /> or in{" "}
        <a href="/settings?section=Chat" className="text-fg underline-offset-2 hover:underline">
          Settings › Chat
        </a>
        .
      </p>
    </div>
  );
}
