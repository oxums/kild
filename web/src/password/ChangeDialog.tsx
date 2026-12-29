// Change your password, or set a first one (D435). What ends and what stays is
// said before. Whoever has none yet signs in once more first, unless they just
// did: a stolen session alone gives nobody a way in that stays.
//
// Research: OWASP Authentication and Session Management cheat sheets (the one
// you have first, a new session after it), ASVS 5.0 7.4.3 (offer to end the
// others), NIST SP 800-63B-4 (show it, allow pasting, no rules about
// characters, say why one is refused), GOV.UK "Passwords" (a Show button
// instead of typing it twice).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { KeyRound } from "lucide-react";
import { useRef, useState, useSyncExternalStore, type MouseEvent } from "react";
import { ApiError } from "@/api/api";
import { qk, sessionQuery } from "@/api/queries";
import { Checkbox } from "@/envs/parts";
import { cn } from "@/lib/cn";
import { focusOnMount } from "@/panel/ops";
import { NewPasswordField, PasswordField, retype, useShake } from "@/screens/fields";
import { MIN_PASSWORD } from "@/screens/password";
import { teamApi } from "@/team/api";
import { ssoStartUrl } from "@/team/logic";
import { useIdentities, useSsoOptions } from "@/team/queries";
import { GitHubMark, useNow } from "@/tokens/parts";
import { Button, buttonVariants } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { browsersOut, dialog, refused, STAYS } from "./logic";

/** Why there is nothing to change: a password would open nothing. */
export const usePasswordOff = () => !!useQuery(sessionQuery).data?.passwordOff && "This Kild only allows single sign-on";

/** Mounted once in the signed-in shell. */
export function ChangePasswordHost() {
  const asked = useSyncExternalStore(dialog.subscribe, dialog.get);
  const [last, setLast] = useState(asked); // stays drawn while it closes
  if (asked && asked !== last) setLast(asked);
  return last ? <ChangePassword key={last} open={asked === last} /> : null;
}

function ChangePassword({ open }: { open: boolean }) {
  const qc = useQueryClient();
  const s = useQuery(sessionQuery).data;
  const [first] = useState(s?.hasPassword === false); // as it was: the dialog does not turn into the other one while it closes
  const [current, setCurrent] = useState("");
  const [next, setNext] = useState("");
  const [others, setOthers] = useState(true);
  const [error, setError] = useState<ReturnType<typeof refused>>();
  const [shaking, shake] = useShake();
  const [late, setLate] = useState(false);
  const now = useNow();
  const off = usePasswordOff();
  const top = useRef<HTMLInputElement>(null);
  const field = useRef<HTMLInputElement>(null);
  const again = !off && first && (late || !s?.firstPasswordUntil || Date.parse(s.firstPasswordUntil) <= now);

  const fail = (e: ReturnType<typeof refused>) => {
    setError(e);
    shake();
    retype((e.at === "current" ? top : field).current);
  };
  const submit = async (e: MouseEvent) => {
    e.preventDefault();
    if (!first && !current) return fail({ at: "current", text: "Enter the password you have now." });
    if (next.length < MIN_PASSWORD) return fail({ at: "next", text: `Use at least ${MIN_PASSWORD} characters.` });
    try {
      const { ended } = await teamApi.changePassword({ current: first ? undefined : current, password: next, keepSessions: first || !others });
      dialog.close();
      toast({ title: first ? "You have a password now" : "Your password is changed", description: browsersOut(ended), tone: "success" });
      void qc.invalidateQueries({ queryKey: qk.session });
    } catch (err) {
      if (err instanceof ApiError && err.code === "sign_in_again") return setLate(true);
      fail(refused(err));
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && dialog.close()}
      title={off ? "Passwords are off" : again ? "Sign in once more first" : first ? "Set a password" : "Change your password"}
      description={
        off
          ? "This Kild only allows single sign-on, so a password would let you in nowhere."
          : again
            ? "You have no password here yet. Setting one takes a fresh sign-in."
            : first
              ? "It lets you in without another provider."
              : undefined
      }
      size="sm"
      initialFocus={first ? field : top}
      footer={
        off || again ? (
          <Button onClick={dialog.close}>Close</Button>
        ) : (
          <>
            <Button variant="ghost" onClick={dialog.close}>
              Cancel
            </Button>
            <Button type="submit" form="change-password" variant="primary" onClick={submit}>
              {first ? "Set the password" : "Change it"}
            </Button>
          </>
        )
      }
    >
      {off ? null : again ? (
        <SignInAgain />
      ) : (
        <form id="change-password" noValidate {...shaking} className={cn("flex flex-col gap-2", shaking.className)}>
          {/* Lets password managers save it for the right account (Chrome's "password forms" guidance). */}
          <input type="text" name="username" autoComplete="username" value={s?.user.email ?? ""} readOnly hidden />
          {!first && (
            <PasswordField ref={top} id="password-current" label="The password you have now" autoComplete="current-password" value={current} onChange={(v) => (setCurrent(v), setError(undefined))} error={error?.at === "current" ? error.text : undefined} />
          )}
          <NewPasswordField ref={field} id="password-new" label="New password" value={next} onChange={(v) => (setNext(v), setError(undefined))} error={error?.at === "next" ? error.text : undefined} about={[s?.user.name ?? "", s?.user.email.split("@")[0] ?? ""]} />
          {!first && (
            // oxlint-disable-next-line jsx-a11y/label-has-associated-control -- Checkbox renders the input inside
            <label className="-mx-2 mt-1 flex cursor-default items-start gap-2.5 rounded-sm px-2 py-1.5 hover:bg-surface-2">
              <span className="mt-0.5 flex">
                <Checkbox checked={others} onChange={setOthers} label="Sign my other browsers out" />
              </span>
              <span className="min-w-0">
                <span className="block leading-5 text-fg">Sign my other browsers out</span>
                <span className="block text-2xs leading-4 text-pretty text-fg-subtle">{STAYS}</span>
              </span>
            </label>
          )}
        </form>
      )}
    </Dialog>
  );
}

function SignInAgain() {
  const providers = useSsoOptions().data?.providers ?? [];
  const ids = useIdentities();
  const mine = providers.filter((p) => ids.data?.some((i) => i.providerId === p.id));
  if (ids.isPending) return <Skeleton className="h-8 w-full" />;
  if (!mine.length) return <p className="text-pretty text-fg-muted">You have no other way in here to do that with. An admin can make you a link: Team → Users → Password link.</p>;
  return (
    <div className="flex flex-col gap-2">
      {mine.map((p, i) => (
        <a key={p.id} ref={i ? undefined : focusOnMount} href={ssoStartUrl(p.id, "/team?section=account&password=true")} className={buttonVariants({ className: "w-full" })}>
          {p.kind === "github" ? <GitHubMark size={15} /> : <KeyRound aria-hidden strokeWidth={1.9} />}
          Sign in with {p.name}
        </a>
      ))}
    </div>
  );
}
