// "Enter your password for this instance": asked once, when a session that came
// through the main instance does something that outlasts it (./again.ts). Then
// what was asked goes on by itself. Mounted once, in the root layout.
//
// Research: GitHub's sudo mode (ask when it matters, then leave people alone
// for a while), OWASP ASVS 3.7.1 (sign in again before sensitive changes).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { KeyRound } from "lucide-react";
import { useRef, useState, useSyncExternalStore, type FormEvent } from "react";
import { ApiError } from "@/api/api";
import { qk, sessionQuery } from "@/api/queries";
import { PasswordField, problemOf } from "@/screens/fields";
import { ssoStartUrl } from "@/team/logic";
import { humanDuration } from "@/tokens/logic";
import { GitHubMark } from "@/tokens/parts";
import { Button, buttonVariants } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { answer, question } from "./again";
import { signInApi } from "./api";
import { sk } from "./queries";

export function ConfirmHereHost() {
  const asked = useSyncExternalStore(question.subscribe, question.get);
  const [last, setLast] = useState(asked); // stays drawn while it closes
  if (asked && asked !== last) setLast(asked);
  return last ? <Ask key={last} open={asked === last} /> : null;
}

function Ask({ open }: { open: boolean }) {
  const qc = useQueryClient();
  const email = useQuery(sessionQuery).data?.user.email ?? "";
  const w = useQuery({ queryKey: sk.welcome(true), queryFn: () => signInApi.welcome(true), enabled: open, retry: false, gcTime: 0 }).data;
  const [password, setPassword] = useState("");
  const [error, setError] = useState<string>();
  const [shake, setShake] = useState(0);
  const input = useRef<HTMLInputElement>(null);
  // Nearly everybody has one, so the field is there at once and does not wait for the answer.
  const field = w?.password ?? true;

  const submit = async (e?: FormEvent) => {
    e?.preventDefault();
    if (!password) return setError("Enter your password for this instance.");
    try {
      await signInApi.confirm({ again: true, password });
      setPassword("");
      void qc.invalidateQueries({ queryKey: qk.session });
      answer(true);
    } catch (err) {
      const p = problemOf(err);
      setError(err instanceof ApiError && err.code === "wrong_password" ? "That is not your password for this instance." : [p.title, p.detail].filter(Boolean).join(": "));
      setShake((n) => n + 1);
      input.current?.select();
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && answer(false)}
      title="Enter your password for this instance"
      description="You came in through the main instance, and this outlasts your session or decides who gets in here."
      size="sm"
      initialFocus={input}
      footer={
        <>
          <Button variant="ghost" onClick={() => answer(false)}>
            Cancel
          </Button>
          {field && (
            <Button variant="primary" disabled={!password} onClick={() => submit()}>
              Go on
            </Button>
          )}
        </>
      }
    >
      {field ? (
        <form onSubmit={submit} key={shake} className={shake ? "k-shake" : undefined}>
          {/* Lets password managers fill the right account (Chrome's "password forms" guidance). */}
          <input type="text" name="username" autoComplete="username" value={email} readOnly hidden />
          <PasswordField ref={input} id="confirm-here-password" label="Password for this instance" autoComplete="current-password" value={password} onChange={(v) => (setPassword(v), setError(undefined))} error={error} hint={w && `This browser is not asked again for ${humanDuration(w.everyMs)}.`} />
        </form>
      ) : w!.providers.length ? (
        <p className="text-pretty text-fg-muted">You have no password here. Sign in with your other account, then do this once more.</p>
      ) : (
        <p className="text-pretty text-fg-muted">You have no password for this instance and no other way in. Ask another admin of this instance to do it.</p>
      )}
      {!!w?.providers.length && (
        <div className="mt-2 flex flex-col gap-2">
          {w.providers.map((p) => (
            <a key={p.id} href={ssoStartUrl(p.id, location.pathname + location.search)} className={buttonVariants({ className: "w-full" })}>
              {p.kind === "github" ? <GitHubMark size={15} /> : <KeyRound aria-hidden strokeWidth={1.9} />}
              Sign in here with {p.name}
            </a>
          ))}
        </div>
      )}
    </Dialog>
  );
}
