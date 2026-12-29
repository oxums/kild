// /reset#token=… (public, D435): whoever holds the link sets a new password for
// one account. The page says whose, who made the link and what ends, and leads
// to the sign-in form: nobody is signed in by a link.
//
// Research: OWASP Forgot Password cheat sheet (a token that works once and
// runs out, no referrer, no automatic sign-in, say what happens to sessions),
// ASVS 5.0 6.4.6 (an admin may start it, and does not choose the password).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { CircleCheck, Clock, KeyRound, LinkIcon, Power } from "lucide-react";
import { useEffect, useRef, useState, type MouseEvent } from "react";
import { ApiError } from "@/api/api";
import { sessionQuery } from "@/api/queries";
import { AuthCard, AuthLayout } from "@/screens/AuthLayout";
import { AutoHeight, Swap } from "@/screens/authorize-parts";
import { FormError, NewPasswordField, problemOf, retype } from "@/screens/fields";
import { MIN_PASSWORD } from "@/screens/password";
import { teamApi, type PasswordLinkView } from "@/team/api";
import { Gone } from "@/team/InvitePage";
import { parsePasswordToken } from "@/team/logic";
import { countdown, fullDate } from "@/tokens/logic";
import { Button } from "@/ui/button";
import { Skeleton } from "@/ui/skeleton";
import { pause, rememberReset, STAYS } from "./logic";

export function ResetPage() {
  const [token] = useState(() => parsePasswordToken(location.hash));
  const q = useQuery({ queryKey: ["password-link", token], queryFn: () => teamApi.inspectPasswordLink(token!), enabled: !!token, retry: false, staleTime: Infinity, gcTime: 0 });
  return (
    <AuthLayout footer={<a href="/signin" className="text-fg-muted underline-offset-2 hover:text-fg hover:underline">Go to sign in</a>}>
      <AuthCard>
        <AutoHeight>
          <Swap k={q.status}>
            {!token ? (
              <Note icon={LinkIcon} title="This link is incomplete" body="The part after “#token=” is missing. Copy the whole link from the message you got." />
            ) : q.isPending ? (
              <Wait />
            ) : q.isError ? (
              <Refused err={q.error} />
            ) : (
              <SetIt token={token} v={q.data} />
            )}
          </Swap>
        </AutoHeight>
      </AuthCard>
    </AuthLayout>
  );
}

const formHeight = "min-h-[316px]"; // whatever the card shows, so that nothing moves when the answer is there

/** The parts of the form, in their places. */
const Wait = () => (
  <div className={`flex flex-col ${formHeight}`} aria-busy>
    <Skeleton className="h-6 w-44" />
    <Skeleton className="mt-3 h-14 w-56" />
    <Skeleton className="mt-10 h-9 w-full" />
    <Skeleton className="mt-auto h-9 w-full" />
  </div>
);

const Note = (p: Parameters<typeof Gone>[0]) => (
  <div className={`grid place-items-center ${formHeight}`}>
    <Gone {...p} />
  </div>
);

function Refused({ err }: { err: unknown }) {
  const e = err instanceof ApiError ? err : undefined;
  if (e?.status === 429) return <Note icon={Clock} title="Too many tries" body={`Too many wrong links were opened from your address. Try again in ${pause(e)}.`} />;
  const p = problemOf(err);
  return <Note icon={e?.code === "account_disabled" ? Power : e?.code === "password_link_gone" ? LinkIcon : KeyRound} title={p.title} body={p.detail ?? "Reload the page. If that does not help, ask an admin whether Kild runs."} />;
}

function SetIt({ token, v }: { token: string; v: PasswordLinkView }) {
  const [password, setPassword] = useState("");
  const [error, setError] = useState<ReturnType<typeof problemOf> | null>(null);
  const [attempt, setAttempt] = useState(0);
  const [gone, setGone] = useState<unknown>();
  const [as, setAs] = useState<string>();
  const qc = useQueryClient();
  const field = useRef<HTMLInputElement>(null);
  useEffect(() => field.current?.focus(), []);
  if (gone) return <Refused err={gone} />;
  if (as) return <Note icon={CircleCheck} title="The new password is set" body={`${v.email} signs in with it from now on. This browser is still signed in as ${as}.`} />;

  const fail = (e: ReturnType<typeof problemOf>) => {
    setError(e);
    setAttempt((n) => n + 1);
    retype(field.current);
  };
  const submit = async (e: MouseEvent) => {
    e.preventDefault();
    if (password.length < MIN_PASSWORD) return fail({ title: `Use at least ${MIN_PASSWORD} characters` });
    try {
      const { email } = await teamApi.usePasswordLink(token, password);
      const other = await qc.fetchQuery({ ...sessionQuery, staleTime: 0 }).catch(() => null); // theirs is over, so this is somebody else's: an admin who tries the link
      if (other) return setAs(other.user.email);
      rememberReset(email);
      location.replace("/signin"); // not a route change: the link leaves the history with the page
    } catch (err) {
      if (err instanceof ApiError && err.code === "password_link_gone") return setGone(err);
      fail(problemOf(err));
    }
  };
  return (
    <form className="flex flex-col" noValidate>
      <h2 className="text-base font-medium text-fg">{v.hasPassword ? "Set a new password" : "Set a password"}</h2>
      <dl className="mt-3 mb-5 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs">
        <dt className="text-fg-subtle">For</dt>
        <dd className="truncate text-fg-muted" title={v.email}>
          {v.email}
        </dd>
        <dt className="text-fg-subtle">Link from</dt>
        <dd className="truncate text-fg-muted">{v.madeBy || "the sign-in page"}</dd>
        <dt className="text-fg-subtle">Works until</dt>
        <dd className="tabular text-fg-muted" title={fullDate(v.expiresAt)}>
          {fullDate(v.expiresAt)} ({countdown(v.expiresAt)})
        </dd>
      </dl>
      <FormError error={error} attempt={attempt} />
      {/* Lets password managers save it for the right account. */}
      <input type="text" name="username" autoComplete="username" value={v.email} readOnly hidden />
      <NewPasswordField ref={field} id="reset-password" label="New password" value={password} onChange={(p) => (setPassword(p), setError(null))} about={[v.name, v.email.split("@")[0] ?? ""]} />
      <p className="mt-4 text-2xs text-pretty text-fg-subtle">It signs you out in every browser. {STAYS}</p>
      <Button type="submit" variant="primary" size="lg" className="mt-3 w-full" onClick={submit}>
        Set the password
      </Button>
    </form>
  );
}
