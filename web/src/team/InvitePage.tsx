// /invite#token=… (public, works signed out). Reads the secret from the URL
// fragment (never sent to the server's logs), shows who invited you and what
// it grants, then: accept as the signed-in account, sign in inline when an
// account exists, or create an account (name + password with the strength
// meter). SSO-only instances send people through their provider and come back
// here. Expired, revoked, used and invalid links each say what to do.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowRight, Clock, LinkIcon, LogOut, MailCheck, UserPlus } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type MouseEvent } from "react";
import { api, ApiError } from "@/api/api";
import { qk, sessionQuery } from "@/api/queries";
import type { Session } from "@/api/types";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { focusOnMount } from "@/panel/ops";
import { AuthCard, AuthLayout } from "@/screens/AuthLayout";
import { FormError, PasswordField, problemOf } from "@/screens/fields";
import { MIN_PASSWORD, passwordStrength } from "@/screens/password";
import { countdown, fullDate } from "@/tokens/logic";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { teamApi, type InviteView } from "./api";
import { goneText, grantText, parseInviteToken, pendingInvite, rememberInvite } from "./logic";
import { Avatar } from "./parts";
import { SsoButtons } from "./SsoButtons";

type Err = { title: string; detail?: string };

export function InvitePage() {
  const [token] = useState(() => (typeof location === "undefined" ? null : (parseInviteToken(location.hash) ?? pendingInvite())));
  const q = useQuery({ queryKey: ["invite", token], queryFn: () => teamApi.inspectInvite(token!), enabled: !!token, retry: false, staleTime: Infinity });
  const session = useQuery({ ...sessionQuery, retry: false });

  let body;
  if (!token) body = <Gone icon={LinkIcon} title="This invite link is incomplete" body="The part after “#token=” is missing. Copy the whole link from the message you got, or ask the person who invited you to send it again." />;
  else if (q.isPending || session.isPending) body = <Loading />;
  else if (q.isError) body = <InspectError err={q.error} />;
  else if (q.data.state !== "pending") body = <Gone icon={Clock} {...goneText(q.data.state)} />;
  else body = <Pending token={token} v={q.data} me={session.data ?? null} />;

  return (
    <AuthLayout wide footer={<a href="/signin" className="text-fg-muted underline-offset-2 hover:text-fg hover:underline">Go to sign in</a>}>
      <AuthCard>{body}</AuthCard>
    </AuthLayout>
  );
}

function Loading() {
  return (
    <div className="flex flex-col gap-3" aria-busy>
      <Skeleton className="h-5 w-48" />
      <Skeleton className="h-4 w-64" />
      <Skeleton className="mt-3 h-9 w-full" />
    </div>
  );
}

function Gone({ icon: Icon, title, body }: { icon: typeof Clock; title: string; body: string }) {
  const spring = useSpring("bouncy");
  return (
    <motion.div initial={{ opacity: 0, scale: 0.97 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className="flex flex-col items-center gap-2 py-2 text-center">
      <span className="mb-1 grid size-10 place-items-center rounded-md bg-surface-2 text-fg-muted shadow-pop">
        <Icon size={18} strokeWidth={1.75} />
      </span>
      <h2 className="text-base font-medium text-fg">{title}</h2>
      <p className="text-[13px] text-pretty text-fg-muted">{body}</p>
    </motion.div>
  );
}

function InspectError({ err }: { err: unknown }) {
  if (err instanceof ApiError && err.status === 429)
    return <Gone icon={Clock} title="Too many tries" body={`This address checked too many invite links. Wait ${err.retryAfter ? `${Math.ceil(err.retryAfter / 60)} minutes` : "a few minutes"} and reload the page.`} />;
  if (err instanceof ApiError && err.status === 404) return <Gone icon={LinkIcon} title="This invite link isn't valid" body={err.detail ?? "Check that you copied all of it, or ask the person who invited you for a new link."} />;
  const p = problemOf(err);
  return <Gone icon={LinkIcon} title={p.title} body={p.detail ?? "Reload the page. If it keeps failing, the Kild server may be down: ask the person who invited you."} />;
}

/** After accepting: the new or updated session, and into the app. */
function useFinish() {
  const qc = useQueryClient();
  const navigate = useNavigate();
  return async (s: Session) => {
    rememberInvite(null);
    qc.setQueryData(qk.session, s);
    await qc.invalidateQueries({ queryKey: qk.projects });
    await navigate({ to: "/" });
  };
}

function Pending({ token, v, me }: { token: string; v: InviteView; me: Session | null }) {
  const [mode, setMode] = useState<"create" | "signin">(v.accountExists ? "signin" : "create");
  const spring = useSpring("snappy");
  const wrongAccount = !!me && !!v.email && me.user.email.toLowerCase() !== v.email.toLowerCase();

  return (
    <div className="flex flex-col">
      <div className="mb-5 flex items-start gap-3">
        <Avatar name={v.invitedBy} email={v.invitedBy} size={36} />
        <div className="min-w-0">
          <h2 className="text-base font-medium text-pretty text-fg">{v.invitedBy || "Someone"} invited you to {v.workspaceName || v.projectName || "Kild"}</h2>
          <p className="mt-0.5 text-[13px] text-fg-muted">{grantText(v)}</p>
        </div>
      </div>
      {v.note && <blockquote className="mb-4 rounded-md bg-surface-2 px-3 py-2 text-[13px] text-pretty text-fg-muted italic">“{v.note}”</blockquote>}
      <dl className="mb-5 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs">
        {v.email && (
          <>
            <dt className="text-fg-subtle">For</dt>
            <dd className="truncate text-fg-muted">{v.email}</dd>
          </>
        )}
        <dt className="text-fg-subtle">Expires</dt>
        <dd className="text-fg-muted tabular" title={fullDate(v.expiresAt)}>
          {countdown(v.expiresAt)} · {fullDate(v.expiresAt)}
        </dd>
      </dl>

      {me ? (
        wrongAccount ? (
          <WrongAccount email={v.email!} me={me} />
        ) : (
          <AcceptSignedIn token={token} me={me} />
        )
      ) : v.ssoOnly ? (
        <div className="flex flex-col gap-2">
          <p className="text-[13px] text-pretty text-fg-muted">This instance only allows single sign-on. Sign in with your identity provider; you'll come back here to accept.</p>
          <SsoButtons redirect="/invite" keepInvite={token} divider={false} />
        </div>
      ) : (
        <>
          <AnimatePresence mode="wait" initial={false}>
            <motion.div key={mode} initial={{ opacity: 0, x: mode === "signin" ? 12 : -12 }} animate={{ opacity: 1, x: 0 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={spring}>
              {mode === "signin" ? <SignInAccept token={token} email={v.email} exists={v.accountExists} /> : <CreateAccount token={token} email={v.email} />}
            </motion.div>
          </AnimatePresence>
          {!(mode === "signin" && v.accountExists) && (
            <button type="button" onClick={() => setMode(mode === "signin" ? "create" : "signin")} className="mt-3 self-center text-xs text-fg-muted underline-offset-2 hover:text-fg hover:underline">
              {mode === "signin" ? "New here? Create an account" : "Already have an account? Sign in to accept"}
            </button>
          )}
          <SsoButtons redirect="/invite" keepInvite={token} className="mt-2" />
        </>
      )}
    </div>
  );
}

function AcceptSignedIn({ token, me }: { token: string; me: Session }) {
  const finish = useFinish();
  const [error, setError] = useState<Err | null>(null);
  const [attempt, setAttempt] = useState(0);
  const accept = async () => {
    try {
      await finish(await teamApi.acceptInvite({ token }));
    } catch (err) {
      setError(problemOf(err));
      setAttempt((n) => n + 1);
    }
  };
  return (
    <>
      <FormError error={error} attempt={attempt} />
      <Button variant="primary" size="lg" iconRight={ArrowRight} className="w-full" onClick={accept}>
        Accept as {me.user.name || me.user.email}
      </Button>
      <p className="mt-2 text-center text-2xs text-fg-subtle">Roles you already have that are higher are kept.</p>
    </>
  );
}

function WrongAccount({ email, me }: { email: string; me: Session }) {
  const qc = useQueryClient();
  const signOut = async () => {
    await api.signOut().catch(() => {});
    qc.setQueryData(qk.session, null);
  };
  return (
    <div className="flex flex-col gap-3">
      <div className="flex gap-2.5 rounded-md bg-warning/10 px-3 py-2.5 text-[13px] text-pretty shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]">
        <MailCheck size={15} className="mt-0.5 shrink-0 text-warning" />
        <div>
          <div className="text-fg">This invite is for {email}</div>
          <div className="mt-0.5 text-xs text-fg-muted">You're signed in as {me.user.email}. Sign out, then sign in or create the account for {email}.</div>
        </div>
      </div>
      <Button size="lg" icon={LogOut} className="w-full" onClick={signOut}>
        Sign out of {me.user.email}
      </Button>
    </div>
  );
}

function SignInAccept({ token, email: fixed, exists }: { token: string; email?: string; exists: boolean }) {
  const finish = useFinish();
  const [email, setEmail] = useState(fixed ?? "");
  const [password, setPassword] = useState("");
  const [error, setError] = useState<Err | null>(null);
  const [attempt, setAttempt] = useState(0);
  const submit = async (e: MouseEvent) => {
    e.preventDefault();
    if (!email.trim() || !password) {
      setError({ title: !email.trim() ? "Enter your email" : "Enter your password" });
      setAttempt((n) => n + 1);
      return;
    }
    try {
      await api.signIn(email.trim(), password);
      await finish(await teamApi.acceptInvite({ token }));
    } catch (err) {
      setError(problemOf(err));
      setAttempt((n) => n + 1);
    }
  };
  return (
    <form className="flex flex-col" noValidate>
      {exists && <p className="mb-3 text-[13px] text-fg-muted">You already have an account. Sign in to accept.</p>}
      <FormError error={error} attempt={attempt} />
      <Field label="Email" htmlFor="inv-signin-email">
        <Input id="inv-signin-email" type="email" inputMode="email" autoComplete="username" spellCheck={false} className="h-9" value={email} readOnly={!!fixed} onChange={(e) => setEmail(e.target.value)} />
      </Field>
      <PasswordField ref={focusOnMount} id="inv-signin-password" label="Password" autoComplete="current-password" value={password} onChange={setPassword} />
      <Button type="submit" variant="primary" size="lg" iconRight={ArrowRight} className="mt-1 w-full" onClick={submit}>
        Sign in and accept
      </Button>
    </form>
  );
}

const meterTone = ["bg-danger", "bg-danger", "bg-warning", "bg-live", "bg-live"];

function CreateAccount({ token, email: fixed }: { token: string; email?: string }) {
  const finish = useFinish();
  const [name, setName] = useState("");
  const [email, setEmail] = useState(fixed ?? "");
  const [password, setPassword] = useState("");
  const [error, setError] = useState<Err | null>(null);
  const [attempt, setAttempt] = useState(0);
  const strength = passwordStrength(password, [name, email.split("@")[0] ?? ""]);
  const fail = (title: string, detail?: string) => {
    setError({ title, detail });
    setAttempt((n) => n + 1);
  };
  const submit = async (e: MouseEvent) => {
    e.preventDefault();
    if (!name.trim()) return fail("Enter your name", "It's how teammates see you.");
    if (!fixed && !/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email.trim())) return fail("Enter your email", "You'll sign in with it.");
    // Only length is enforced (auth.password.min_length on the server); strength is advice.
    if (password.length < MIN_PASSWORD) return fail(`Use at least ${MIN_PASSWORD} characters`, strength.tip);
    try {
      await finish(await teamApi.acceptInvite({ token, name: name.trim(), email: fixed ? undefined : email.trim(), password }));
    } catch (err) {
      setError(problemOf(err));
      setAttempt((n) => n + 1);
    }
  };
  const score = password ? strength.score : -1;
  return (
    <form className="flex flex-col" noValidate>
      <FormError error={error} attempt={attempt} />
      <Field label="Your name" htmlFor="inv-name">
        <Input ref={focusOnMount} id="inv-name" autoComplete="name" className="h-9" value={name} onChange={(e) => setName(e.target.value)} />
      </Field>
      <Field label="Email" htmlFor="inv-email" hint={fixed ? "The invite is for this address." : undefined}>
        <Input id="inv-email" type="email" inputMode="email" autoComplete="username" spellCheck={false} className="h-9" value={email} readOnly={!!fixed} onChange={(e) => setEmail(e.target.value)} />
      </Field>
      <PasswordField id="inv-password" label="Password" autoComplete="new-password" value={password} onChange={setPassword} hint={password ? `${strength.label} · ${strength.tip}` : strength.tip} />
      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a segmented bar; <meter> can't be styled this way across browsers */}
      <div role="meter" aria-label="Password strength" aria-valuemin={0} aria-valuemax={4} aria-valuenow={Math.max(0, score)} className="-mt-2 mb-4 flex gap-1">
        {[0, 1, 2, 3].map((i) => (
          <span key={i} className="h-1 flex-1 overflow-hidden rounded-full bg-surface-3">
            <span
              className={cn(
                "block h-full w-full origin-left rounded-full transition-[scale,background-color] duration-[calc(320ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.36,0.64,1)]",
                meterTone[Math.max(0, score)],
                score >= i && score > 0 ? "scale-x-100" : i === 0 && score === 0 ? "scale-x-50" : "scale-x-0",
              )}
            />
          </span>
        ))}
      </div>
      <Button type="submit" variant="primary" size="lg" icon={UserPlus} className="w-full" onClick={submit}>
        Create account and accept
      </Button>
    </form>
  );
}
