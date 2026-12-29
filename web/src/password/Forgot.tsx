// "Forgot your password?" on the sign-in page (D435). The answer is the same
// for every address, so the page tells nobody who has an account here.
//
// Research: OWASP Forgot Password cheat sheet (one answer, no hint in its
// time), web.dev sign-in form best practices (near the form, address taken
// over), GitLab and Grafana (self-hosted: the server's own command line is the
// way in for the owner).
import { ArrowLeft, MailCheck } from "lucide-react";
import { useState, type MouseEvent } from "react";
import { focusOnMount } from "@/panel/ops";
import { FormError, problemOf } from "@/screens/fields";
import { teamApi } from "@/team/api";
import { useSsoOptions } from "@/team/queries";
import { CodeBlock } from "@/tokens/parts";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { RESET_COMMAND } from "./logic";

const text = "text-[13px] text-pretty text-fg-muted";

export function Forgot({ email: known, onBack }: { email: string; onBack(): void }) {
  const { ssoOnly, passwordMail } = useSsoOptions().data ?? {};
  const mails = !ssoOnly && passwordMail !== false; // not known yet: the form, whose answer says it too
  const [email, setEmail] = useState(known);
  const [sent, setSent] = useState(false);
  const [error, setError] = useState<ReturnType<typeof problemOf> | null>(null);
  const [attempt, setAttempt] = useState(0);

  const send = async (e: MouseEvent) => {
    e.preventDefault();
    try {
      if (!/^[^\s@]+@[^\s@]+$/.test(email.trim())) throw new Error("Enter your email");
      await teamApi.requestPasswordLink(email.trim());
      setSent(true);
    } catch (err) {
      setError(problemOf(err));
      setAttempt((n) => n + 1);
    }
  };

  return (
    <div className="flex flex-col gap-4">
      {/* The button or the field that had the focus is gone then: the heading takes it, and is read out. */}
      <h2 key={String(sent)} ref={sent || !mails ? focusOnMount : undefined} tabIndex={-1} className="k-no-ring text-base font-medium text-fg outline-none">
        {sent ? "Look into your mail" : "Forgot your password?"}
      </h2>
      {sent ? (
        <output className="flex gap-2.5">
          <MailCheck size={16} aria-hidden className="mt-0.5 shrink-0 text-live" />
          <span className={text}>
            If <span className="wrap-anywhere text-fg">{email.trim()}</span> has an account here, a link to set a new password is on its way. Nothing after a few minutes? Look under spam, or ask an admin for a link.
          </span>
        </output>
      ) : mails ? (
        <form className="flex flex-col" noValidate>
          <p className={`${text} mb-4`}>Kild mails you a link to set a new one. It works once.</p>
          <FormError error={error} attempt={attempt} />
          <Field label="Email" htmlFor="forgot-email">
            <Input ref={focusOnMount} id="forgot-email" type="email" inputMode="email" autoComplete="username" spellCheck={false} className="h-9" value={email} onChange={(e) => setEmail(e.target.value)} />
          </Field>
          <Button type="submit" variant="primary" size="lg" className="mt-1 w-full" onClick={send}>
            Send the link
          </Button>
        </form>
      ) : (
        <p className={text}>
          {ssoOnly ? "This Kild only allows single sign-on: go back and sign in with your provider." : "Ask an admin for a link to set a new one: Team → Users → Reset password. This Kild sends no password mails."}
        </p>
      )}
      <div className="flex flex-col gap-1.5">
        <p className="text-2xs text-fg-subtle">Is this your Kild? On its server, this sets a new one too:</p>
        <CodeBlock code={RESET_COMMAND} what="the command" />
      </div>
      <Button variant="ghost" size="sm" icon={ArrowLeft} className="self-center" onClick={onBack}>
        Back to sign in
      </Button>
    </div>
  );
}
