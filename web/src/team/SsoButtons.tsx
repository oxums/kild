// Sign-in page seam: "Sign in with …" buttons for the enabled identity
// providers (GET /v1/sso), and the callback's ?sso_error= shown as an
// explained error. Buttons are full page navigations to the server's flow.
// Providers get one button each, under the form, so a long list never pushes
// the password form down (WorkOS's "NASCAR problem").
import { KeyRound, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { GitHubMark } from "@/tokens/parts";
import { buttonVariants } from "@/ui/button";
import { afterSignIn, pendingInvite, rememberInvite, ssoStartUrl } from "./logic";
import { useSsoOptions } from "./queries";

/** The callback's error, read once from ?sso_error= and removed from the address bar (a reload shouldn't show it again).
 *  main: it happened on the way through the main instance (via=main), whose texts say what to do themselves. */
function useSsoError(): { text: string; main: boolean } | null {
  const [err] = useState(() => {
    if (typeof location === "undefined") return null;
    const u = new URL(location.href);
    const text = u.searchParams.get("sso_error");
    if (!text) return null;
    const main = u.searchParams.get("via") === "main";
    u.searchParams.delete("sso_error");
    u.searchParams.delete("via");
    history.replaceState(history.state, "", u.pathname + u.search + u.hash);
    return { text, main };
  });
  return err;
}

/** Why an SSO sign-in fails most often, keyed by words in the server's explanation, so the error also says how to fix it. */
function fixFor(e: string): string {
  const s = e.toLowerCase();
  if (s.includes("disabled")) return "Ask an admin to enable your account under Team → Users.";
  if (s.includes("domain")) return "Use an account in an allowed domain, or ask an admin to add yours to the provider's allowed domains.";
  if (s.includes("no account") || s.includes("invite")) return "Ask an admin for an invite link, or to turn on “Create accounts on first sign-in” for this provider.";
  if (s.includes("password")) return "Sign in with your password below, then connect the provider under Team → Linked accounts.";
  return "Try again. If it keeps failing, an admin can check the provider under Team → Single sign-on (Test), and `kild logs` on the server.";
}

export function SsoError({ className }: { className?: string }) {
  const err = useSsoError();
  const spring = useSpring("bouncy");
  return (
    <AnimatePresence initial={true}>
      {err && (
        <motion.div initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} transition={spring} className={cn("overflow-hidden", className)}>
          <div role="alert" className="mb-4 flex gap-2.5 rounded-md bg-danger/10 px-3 py-2.5 text-[13px] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_30%,transparent)]">
            <TriangleAlert size={15} className="mt-0.5 shrink-0 text-danger" />
            <div className="min-w-0">
              <div className="text-fg">{err.main ? "You are not signed in yet" : "Single sign-on didn't finish"}</div>
              <div className="mt-0.5 text-xs text-pretty text-fg-muted">{err.text}</div>
              {!err.main && <div className="mt-1 text-xs text-fg">{fixFor(err.text)}</div>}
            </div>
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/**
 * Provider buttons. `redirect`: where to land after signing in (same-origin path).
 * `keepInvite`: remember the open invite so /invite can finish after the round trip.
 */
export function SsoButtons({ redirect, keepInvite, className, divider = true }: { redirect?: string; keepInvite?: string | null; className?: string; divider?: boolean }) {
  const q = useSsoOptions();
  const providers = q.data?.providers ?? [];
  const spring = useSpring("snappy");
  const [going, setGoing] = useState<string | null>(null);
  const target = redirect ?? (pendingInvite() ? "/invite" : afterSignIn(new URLSearchParams(location.search).get("next")));
  if (!providers.length) return null;
  return (
    <motion.div initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} transition={spring} className={cn("flex flex-col gap-2", className)}>
      {divider && (
        <div className="my-1 flex items-center gap-3 text-2xs text-fg-subtle">
          <span className="h-px flex-1 bg-line" />
          {q.data?.ssoOnly ? "Sign in with" : "or"}
          <span className="h-px flex-1 bg-line" />
        </div>
      )}
      {providers.map((p) => (
        <a
          key={p.id}
          href={ssoStartUrl(p.id, target)}
          onClick={() => {
            if (keepInvite) rememberInvite(keepInvite);
            setGoing(p.id);
          }}
          aria-busy={going === p.id || undefined}
          className={cn(buttonVariants({ size: "lg" }), "w-full", going === p.id && "opacity-70")}
        >
          {p.kind === "github" ? <GitHubMark size={16} /> : <KeyRound aria-hidden strokeWidth={1.9} />}
          Sign in with {p.name}
        </a>
      ))}
    </motion.div>
  );
}

/** Whether password sign-in is off (the sign-in page explains it above the form). */
export function useSsoOnly(): boolean {
  return !!useSsoOptions().data?.ssoOnly;
}

/** Top of the sign-in form: the callback's error, and a note when password sign-in is off. */
export function SignInNotice() {
  const only = useSsoOnly();
  return (
    <>
      <SsoError />
      {only && <p className="mb-4 rounded-md bg-surface-2 px-3 py-2 text-xs text-pretty text-fg-muted">This instance uses single sign-on: use a button below. Password sign-in is only for the owner's emergency access.</p>}
    </>
  );
}
