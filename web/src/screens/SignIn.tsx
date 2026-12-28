// Sign in. Labels above fields, correct autocomplete tokens, show/hide and a
// Caps Lock hint, and errors that say what happened
// (https://web.dev/articles/sign-in-form-best-practices).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowRight } from "lucide-react";
import { useState, type MouseEvent } from "react";
import { api } from "@/api/api";
import { qk, sessionQuery } from "@/api/queries";
import { MainButton } from "@/peers/signin/MainButton";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { focusOnMount } from "@/panel/ops";
import { AuthCard, AuthLayout } from "./AuthLayout";
import { FormError, PasswordField, problemOf } from "./fields";
import { afterSignIn } from "@/team/logic";
import { useSsoOptions } from "@/team/queries";
import { SignInNotice, SsoButtons } from "@/team/SsoButtons";

export function SignInScreen() {
  const qc = useQueryClient();
  const navigate = useNavigate();
  // again: signed in already, and asked once more for another instance that uses this one's sign-in.
  const [search] = useState(() => new URLSearchParams(location.search));
  const again = search.has("again");
  const known = useQuery({ ...sessionQuery, enabled: again }).data?.user.email;
  const [typed, setEmail] = useState<string>();
  const email = typed ?? (again ? (known ?? "") : "");
  const [password, setPassword] = useState("");
  const [error, setError] = useState<{ title: string; detail?: string } | null>(null);
  const [attempt, setAttempt] = useState(0);
  const named = !!useSsoOptions().data?.main;
  const [above] = useState(named); // a name that comes later goes below the form, so nobody loses the field they type in
  const setup = useQuery({ queryKey: ["setup-status"], queryFn: () => api.setupStatus(), staleTime: 60_000 });

  const submit = async (e: MouseEvent) => {
    e.preventDefault();
    if (!email.trim() || !password) {
      setError({ title: !email.trim() ? "Enter your email" : "Enter your password" });
      setAttempt((n) => n + 1);
      return;
    }
    try {
      const session = await api.signIn(email.trim(), password);
      setError(null);
      qc.setQueryData(qk.session, session);
      await qc.invalidateQueries({ queryKey: qk.session });
      const next = afterSignIn(new URLSearchParams(location.search).get("next"));
      if (next.startsWith("/v1/")) location.assign(next); // a page of the server: opening a protected service, or an editor
      else await navigate({ href: next });
    } catch (err) {
      setError(problemOf(err));
      setAttempt((n) => n + 1);
    }
  };

  return (
    <AuthLayout
      footer={
        setup.data && !setup.data.setupComplete ? (
          <a href="/setup" className="text-fg-muted underline-offset-2 hover:text-fg hover:underline">
            First run? Set up this instance
          </a>
        ) : null
      }
    >
      <AuthCard>
        {!again && above && <MainButton next={search.get("next")} />}
        <form className="flex flex-col" aria-label="Sign in" noValidate>
          <SignInNotice />
          {again && <p className="mb-4 rounded-md bg-surface-2 px-3 py-2 text-xs text-pretty text-fg-muted">The instance you come from asks for a recent sign-in. Sign in here once more and you go on to it.</p>}
          <FormError error={error} attempt={attempt} />
          <Field label="Email" htmlFor="signin-email">
            <Input
              ref={again && known ? undefined : focusOnMount}
              id="signin-email"
              type="email"
              inputMode="email"
              autoComplete="username"
              spellCheck={false}
              required
              className="h-9"
              value={email}
              onChange={(e) => setEmail(e.target.value)}
            />
          </Field>
          <PasswordField ref={again && known ? focusOnMount : undefined} id="signin-password" label="Password" autoComplete="current-password" value={password} onChange={setPassword} />
          <Button type="submit" variant="primary" size="lg" iconRight={ArrowRight} className="mt-1 w-full" onClick={submit}>
            Sign in
          </Button>
        </form>
        {!again && !above && <MainButton next={search.get("next")} below />}
        <SsoButtons className="mt-3" />
      </AuthCard>
    </AuthLayout>
  );
}
