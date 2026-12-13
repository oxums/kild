// Sign in. Labels above fields, correct autocomplete tokens, show/hide and a
// Caps Lock hint, and errors that say what happened
// (https://web.dev/articles/sign-in-form-best-practices).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowRight } from "lucide-react";
import { useState, type MouseEvent } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { focusOnMount } from "@/panel/ops";
import { AuthCard, AuthLayout } from "./AuthLayout";
import { FormError, PasswordField, problemOf } from "./fields";
import { SignInNotice, SsoButtons } from "@/team/SsoButtons";

export function SignInScreen() {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState<{ title: string; detail?: string } | null>(null);
  const [attempt, setAttempt] = useState(0);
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
      await navigate({ to: "/" });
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
        ) : (
          "Forgot your password? Ask an admin of this instance to reset it."
        )
      }
    >
      <AuthCard>
        <form className="flex flex-col" noValidate>
          <h2 className="mb-1 text-base font-medium text-fg">Sign in</h2>
          <p className="mb-5 text-[13px] text-fg-muted">Welcome back. Your canvas is where you left it.</p>
          <SignInNotice />
          <FormError error={error} attempt={attempt} />
          <Field label="Email" htmlFor="signin-email">
            <Input
              ref={focusOnMount}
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
          <PasswordField id="signin-password" label="Password" autoComplete="current-password" value={password} onChange={setPassword} />
          <Button type="submit" variant="primary" size="lg" iconRight={ArrowRight} className="mt-1 w-full" onClick={submit}>
            Sign in
          </Button>
        </form>
        <SsoButtons className="mt-3" />
      </AuthCard>
    </AuthLayout>
  );
}
