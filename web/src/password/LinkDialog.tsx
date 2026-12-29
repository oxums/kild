// An admin's link with which somebody sets a new password (D435): mailed, or
// shown once to pass on. The admin never learns the password and never picks it.
import { useQueryClient } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { queryClient } from "@/app/queryClient";
import { ErrorNote } from "@/envs/parts";
import { useReduce, useSpring } from "@/lib/motion";
import { problemOf } from "@/screens/fields";
import { teamApi, type TeamUser } from "@/team/api";
import { fail } from "@/team/ops";
import { tm, upsert, useSsoOptions } from "@/team/queries";
import { fullDate } from "@/tokens/logic";
import { CopyPill } from "@/tokens/parts";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { toast } from "@/ui/toast";

const same = (u: TeamUser) => (x: TeamUser) => x.id === u.id;

export async function withdrawLink(u: TeamUser) {
  upsert(queryClient, tm.users, { ...u, passwordLinkUntil: undefined }, same(u));
  try {
    await teamApi.revokePasswordLink(u.id);
    toast({ title: "The link does not work any more", tone: "success", duration: 2400 });
  } catch (err) {
    upsert(queryClient, tm.users, u, same(u));
    fail("Couldn't withdraw the link", err);
  }
}

export function PasswordLinkDialog({ user, onClose }: { user?: TeamUser; onClose(): void }) {
  // It stays drawn while it closes, and starts anew the next time: the link that was shown is not shown again.
  const [was, setWas] = useState<TeamUser>();
  const [last, setLast] = useState<{ u: TeamUser; n: number }>();
  if (user !== was) {
    setWas(user);
    if (user) setLast({ u: user, n: (last?.n ?? 0) + 1 });
  }
  return last ? <PasswordLink key={last.n} u={last.u} open={!!user} onClose={onClose} /> : null;
}

function PasswordLink({ u, open, onClose }: { u: TeamUser; open: boolean; onClose(): void }) {
  const qc = useQueryClient();
  const mails = !!useSsoOptions().data?.passwordMail && u.role === "user"; // whoever sets the mail server could read an admin's
  const [made, setMade] = useState<{ url?: string; expiresAt: string }>();
  const [error, setError] = useState<string | null>(null);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const name = u.name || u.email;

  const make = async (send: boolean) => {
    try {
      const l = await teamApi.createPasswordLink(u.id, send);
      upsert(qc, tm.users, { ...u, passwordLinkUntil: l.expiresAt }, same(u));
      if (!send) return setMade(l);
      toast({ title: `The link is on its way to ${u.email}`, description: `It works once, until ${fullDate(l.expiresAt)}.`, tone: "success" });
      onClose();
    } catch (err) {
      const p = problemOf(err);
      setError([p.title, p.detail].filter(Boolean).join(": "));
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={u.hasPassword ? `A new password for ${name}` : `A password for ${name}`}
      description={made ? undefined : `${name} sets it with a link that works once. You do not see it.${u.hasPassword ? " Until then nothing changes, and then every browser of theirs is signed out." : ""}`}
      footer={
        made ? (
          <Button variant="primary" onClick={onClose}>
            Done
          </Button>
        ) : (
          <>
            <Button variant="ghost" onClick={onClose}>
              Cancel
            </Button>
            <Button variant={mails ? "secondary" : "primary"} onClick={() => make(false)}>
              Show the link
            </Button>
            {mails && (
              <Button variant="primary" onClick={() => make(true)}>
                Mail it to them
              </Button>
            )}
          </>
        )
      }
    >
      <AnimatePresence mode="popLayout" initial={false}>
        {made ? (
          <motion.div key="made" initial={{ opacity: 0, scale: reduce ? 1 : 0.96, y: reduce ? 0 : 8 }} animate={{ opacity: 1, scale: 1, y: 0 }} transition={spring} className="flex flex-col gap-3">
            <div className="flex items-center gap-2 rounded-md bg-bg/70 p-2 shadow-[0_0_0_1px_var(--color-line)]">
              <code className="min-w-0 flex-1 truncate px-1 font-mono text-[12px] text-fg select-all">{made.url}</code>
              <CopyPill text={made.url!} what="link" primary />
            </div>
            <p className="flex items-start gap-1.5 text-xs text-pretty text-warning">
              <span className="mt-[5px] inline-block size-1.5 shrink-0 rounded-full bg-warning" aria-hidden />
              Copy it now, it is not shown again. Whoever opens it first sets the password, so send it where only {name} reads it. It works until {fullDate(made.expiresAt)}.
            </p>
          </motion.div>
        ) : error ? (
          <ErrorNote key="error" text={error} />
        ) : null}
      </AnimatePresence>
    </Dialog>
  );
}
