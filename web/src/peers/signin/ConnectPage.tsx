// /signin/connect: somebody just came back from the main instance, which said
// who they are over there. Nobody is signed in here yet. The first time they
// prove which account here is theirs, with the password for this instance or by
// signing in with another provider: an address is never enough, because anybody
// can type one over there. An admin confirms with that password as well.
//
// Research: "Pre-hijacked accounts" (Sudhodanan and Paverd, USENIX Security
// 2022: linking by address is how accounts are taken over), Keycloak's first
// broker login (prove the existing account), RFC 9700 4.7.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowRight, KeyRound, Link2, ShieldCheck, TimerOff } from "lucide-react";
import { useState, type MouseEvent, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { sessionQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { focusOnMount } from "@/panel/ops";
import { AuthCard, AuthLayout } from "@/screens/AuthLayout";
import { AutoHeight, Loading, Notice, Swap } from "@/screens/authorize-parts";
import { FormError, PasswordField, problemOf } from "@/screens/fields";
import { afterSignIn, ssoStartUrl } from "@/team/logic";
import { humanDuration } from "@/tokens/logic";
import { GitHubMark } from "@/tokens/parts";
import { Button, buttonVariants } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { signInApi, type MainWelcome } from "./api";
import { oneOf } from "./logic";
import { sk } from "./queries";

export function ConnectPage() {
  const q = useQuery({ queryKey: sk.welcome(false), queryFn: () => signInApi.welcome(false), retry: false, staleTime: Infinity, gcTime: 0 });
  const [gone, setGone] = useState<unknown>();
  const [create, setCreate] = useState(false);
  const w = q.data;
  const error = gone ?? q.error;
  const again = (
    <a href="/signin" className={buttonVariants()}>
      Go to the sign-in page
    </a>
  );
  return (
    <AuthLayout
      wide
      footer={
        // Its place is kept while the name is not known: the card above it is centred.
        <a href="/signin" className={cn("text-fg-muted underline-offset-2 hover:text-fg hover:underline", (!w || !!error) && "invisible")}>
          Sign in without {w?.main}
        </a>
      }
    >
      <AuthCard>
        <AutoHeight>
          <Swap k={error ? "error" : !w ? "wait" : w.kind === "confirm" ? "confirm" : create ? "create" : "connect"}>
            {error ? (
              <Notice icon={TimerOff} tone="warn" title={problemOf(error).title} body={problemOf(error).detail ?? ""} action={isOver(error) ? again : <Button onClick={() => q.refetch()}>Try again</Button>} />
            ) : !w ? (
              <Loading />
            ) : (
              <Prove w={w} create={create} onCreate={setCreate} onGone={setGone} />
            )}
          </Swap>
        </AutoHeight>
      </AuthCard>
    </AuthLayout>
  );
}

/** Nothing on this page can go on: whatever came back from over there does not count any more. */
const isOver = (e: unknown) => e instanceof ApiError && (e.status === 410 || e.status === 409 || e.status === 404);

function Prove({ w, create, onCreate, onGone }: { w: MainWelcome; create: boolean; onCreate(v: boolean): void; onGone(e: unknown): void }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState<{ title: string; detail?: string } | null>(null);
  const [attempt, setAttempt] = useState(0);
  const connect = w.kind === "connect";
  const asksEmail = connect && !create && !w.ready;
  const asksPassword = create || (w.password && !w.ready);
  const fail = (e: { title: string; detail?: string }) => {
    setError(e);
    setAttempt((n) => n + 1);
  };
  const submit = async (e: MouseEvent) => {
    e.preventDefault();
    if (asksEmail && !email.trim()) return fail({ title: "Enter your email" });
    if (asksPassword && !password) return fail({ title: create ? "Choose a password" : "Enter your password" });
    try {
      const done = await signInApi.confirm({ ...(asksEmail && { email: email.trim() }), ...(asksPassword && { password }), ...(create && { create }) });
      setPassword("");
      await qc.fetchQuery({ ...sessionQuery, staleTime: 0 });
      const next = afterSignIn(done.redirect);
      if (next.startsWith("/v1/")) location.assign(next); // a page of the server
      else await navigate({ href: next, replace: true });
    } catch (err) {
      if (err instanceof ApiError && err.code === "arrival_gone") return onGone(err);
      fail(problemOf(err));
    }
  };
  const there = (
    <>
      {w.main} says you are <b className="font-medium text-fg">{w.name || w.email || "somebody it knows"}</b>
      {w.name && w.email && <span className="wrap-anywhere"> ({w.email})</span>}.
    </>
  );
  return (
    <form className="flex flex-col" noValidate aria-label={connect ? "Connect your account" : "Confirm that it is you"}>
      {create ? (
        <Head icon={<KeyRound size={16} strokeWidth={1.9} />} title="Make your account here">
          {there} Choose a password for this instance: with it you get in when {w.main} is down.
        </Head>
      ) : connect ? (
        <Head icon={<Link2 size={16} strokeWidth={1.9} />} title="Connect your account">
          {there} {w.ready ? "Connect it to the account you just signed in to here." : `Sign in to your account on this instance once. After that, ${w.main} signs you in here.`}
        </Head>
      ) : (
        <Head icon={<ShieldCheck size={16} strokeWidth={1.9} />} title="Confirm that it is you">
          You are an admin here, so {w.main} alone does not let you in. This browser is not asked again for {humanDuration(w.everyMs)}.
        </Head>
      )}
      <FormError error={error} attempt={attempt} />
      {w.ready && !create && <p className="mb-4 truncate rounded-md bg-surface-2 px-3 py-2 text-[13px] text-fg">{w.you}</p>}
      {asksEmail && (
        <Field label="Email for this instance" htmlFor="connect-email">
          <Input ref={focusOnMount} id="connect-email" type="email" inputMode="email" autoComplete="username" spellCheck={false} required className="h-9" value={email} onChange={(e) => setEmail(e.target.value)} />
        </Field>
      )}
      {asksPassword && <PasswordField ref={asksEmail ? undefined : focusOnMount} id="connect-password" label={create ? "New password for this instance" : "Password for this instance"} autoComplete={create ? "new-password" : "current-password"} value={password} onChange={setPassword} />}
      {(asksPassword || w.ready) && (
        <Button type="submit" variant="primary" size="lg" iconRight={ArrowRight} className="mt-1 w-full" onClick={submit}>
          {create ? "Make my account" : connect ? "Connect" : "Sign in"}
        </Button>
      )}
      {!create && !w.ready && w.providers.length > 0 && (
        <div className="mt-3 flex flex-col gap-2">
          {w.providers.map((p) => (
            <a key={p.id} href={ssoStartUrl(p.id, "/signin/connect")} className={buttonVariants({ size: "lg", className: "w-full" })}>
              {p.kind === "github" ? <GitHubMark size={16} /> : <KeyRound aria-hidden strokeWidth={1.9} />}
              {connect ? `Sign in here with ${p.name}` : `Use ${p.name} instead`}
            </a>
          ))}
        </div>
      )}
      {!asksPassword && !w.ready && !w.providers.length && <p className="text-xs text-pretty text-fg-muted">You have no password for this instance and no other way in. Ask another admin of this instance to help you in.</p>}
      {connect && !w.ready && (
        <p className="mt-4 text-center text-xs text-pretty text-fg-subtle">
          {create ? (
            <TextButton onClick={() => (onCreate(false), setPassword(""), setError(null))}>I have an account here already</TextButton>
          ) : w.create ? (
            <>
              No account here? <TextButton onClick={() => (onCreate(true), setPassword(""), setError(null))}>Make one</TextButton>
            </>
          ) : (
            `No account here? ${w.ask.length ? `Ask ${oneOf(w.ask)}` : "Ask an admin of this instance"} for an invite.`
          )}
        </p>
      )}
    </form>
  );
}

const TextButton = ({ onClick, children }: { onClick(): void; children: ReactNode }) => (
  <button type="button" onClick={onClick} className="k-ring rounded-xs text-fg-muted underline-offset-2 outline-none hover:text-fg hover:underline">
    {children}
  </button>
);

function Head({ icon, title, children }: { icon: ReactNode; title: string; children: ReactNode }) {
  return (
    <div className="mb-4 flex items-start gap-3">
      <span className="grid size-9 shrink-0 place-items-center rounded-md bg-surface-3 text-fg">{icon}</span>
      <div className="min-w-0">
        <h2 className="text-base font-medium text-pretty text-fg">{title}</h2>
        <p className="mt-0.5 text-[13px] text-pretty text-fg-muted">{children}</p>
      </div>
    </div>
  );
}
