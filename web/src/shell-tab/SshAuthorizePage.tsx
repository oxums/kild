// /ssh/authorize?pub=<key>: the link the SSH gateway prints for a key no
// account has. Public route: signed out it signs in inline (password or SSO,
// which returns here with the key). Then it shows the key's type and SHA256
// fingerprint in large type to compare with the terminal, an optional label,
// whose account it joins and a phishing warning, and Authorize / Cancel. A key
// already on the account says so; Authorize re-reads the keys right before
// the PUT (which replaces the whole list) so nothing added meanwhile is lost.
//
// Modeled on GitHub's "Add new SSH key" (title, fingerprint shown after) and
// on the cross-device BCP's advice for /cli/authorize: compare a value shown
// on both screens, and say plainly who should click.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Ban, Fingerprint, KeyRound, Link2Off, RotateCcw, ShieldCheck, TriangleAlert, User } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { ApiError } from "@/api/api";
import { qk, sessionQuery } from "@/api/queries";
import type { Session } from "@/api/types";
import { sshAuthorizeRoute } from "@/app/router";
import { AuthCard, AuthLayout } from "@/screens/AuthLayout";
import { useSetting } from "@/settings/store";
import { AutoHeight, CheckBurst, InlineSignIn, Loading, Notice, Rich, SignedInAs, Swap } from "@/screens/authorize-parts";
import { ProblemCard, problemOf, type Problem } from "@/tokens/parts";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { shellApi } from "./api";
import { authorizedKeysLine, fingerprint, keyFromParam, keyTypeLabel, type KeyProblem, type WireKey } from "./sshkey";

/** The SSH dialog's query, shared so an open dialog sees the new key. */
const sshKey = ["shell", "ssh", undefined] as const;

export function SshAuthorizePage() {
  const { pub } = sshAuthorizeRoute.useSearch();
  const key = keyFromParam(pub);
  const session = useQuery({ ...sessionQuery, retry: false });
  const me = session.data ?? null;
  const fp = useQuery({ queryKey: ["ssh-authorize", "fingerprint", pub], queryFn: () => fingerprint((key as WireKey).wire), enabled: typeof key !== "string", staleTime: Infinity });

  let view: { key: string; node: ReactNode };
  if (typeof key === "string") view = { key: "bad", node: <BadLink problem={key} /> };
  else if (session.isPending || fp.isPending) view = { key: "loading", node: <Loading /> };
  else if (!me) view = { key: "signin", node: <SignIn pub={pub!} fp={fp.data!} /> };
  else view = { key: "key", node: <KeyStep k={key} fp={fp.data!} me={me} /> };

  return (
    <AuthLayout wide footer={me ? <SignedInAs me={me} /> : <a href="/signin" className="text-fg-muted underline-offset-2 hover:text-fg hover:underline">Go to sign in</a>}>
      <AuthCard>
        <AutoHeight>
          <Swap k={view.key}>{view.node}</Swap>
        </AutoHeight>
      </AuthCard>
    </AuthLayout>
  );
}

const BAD: Record<KeyProblem, string> = {
  missing: "It has no key in it.",
  encoding: "The key in it isn't readable, so part of it was probably lost while copying.",
  truncated: "The key in it is cut short, so the end of the link was probably lost while copying.",
  shape: "The key in it has extra or malformed data.",
  type: "It holds a key type Kild doesn't accept (ED25519, RSA, ECDSA and security keys are).",
};

function BadLink({ problem }: { problem: KeyProblem }) {
  return (
    <Notice
      icon={Link2Off}
      tone="warn"
      title="This link is incomplete or damaged"
      body={`${BAD[problem]} Copy the whole link from your terminal again (terminals sometimes break long links across lines), or add the key by hand: open any service's SSH dialog and paste your \`~/.ssh/id_ed25519.pub\` under Your public keys.`}
    />
  );
}

/** The fingerprint the way the terminal prints it: dim prefix, the hash in large mono type that wraps evenly. */
function Print({ fp, size = "lg" }: { fp: string; size?: "lg" | "sm" }) {
  const [pre, hash] = fp.split(":");
  return (
    <span className={size === "lg" ? "font-mono text-[17px] leading-6 font-semibold break-all text-fg select-all" : "font-mono text-xs break-all text-fg select-all"}>
      <span className="text-fg-subtle">{pre}:</span>
      {hash}
    </span>
  );
}

function SignIn({ pub, fp }: { pub: string; fp: string }) {
  return (
    <InlineSignIn
      id="ssh-signin"
      icon={KeyRound}
      title="Sign in to authorize your SSH key"
      subtitle="Then you'll check its fingerprint and add it to your account."
      redirect={`/ssh/authorize?pub=${encodeURIComponent(pub)}`}
      above={
        <p className="mb-3 flex items-center gap-2 rounded-md bg-surface-2 px-2.5 py-1.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
          <Fingerprint size={13} className="shrink-0 text-fg-subtle" aria-hidden />
          <span className="min-w-0 truncate">
            <Print fp={fp} size="sm" />
          </span>
        </p>
      }
    />
  );
}

// ---------------------------------------------------------------- signed in

type Phase = "review" | "cancelled" | "done";

/** True when the account already has this key (same fingerprint, or the same key body). */
const has = (keys: { fingerprint: string; line: string }[], fp: string, body: string) => keys.some((x) => x.fingerprint === fp || x.line.split(/\s+/)[1] === body);

function KeyStep({ k, fp, me }: { k: WireKey; fp: string; me: Session }) {
  const q = useQuery({ queryKey: sshKey, queryFn: () => shellApi.ssh(), retry: false });
  const [phase, setPhase] = useState<Phase>("review");
  const body = authorizedKeysLine(k).split(" ")[1]!;

  let view: { key: string; node: ReactNode };
  if (phase === "done") view = { key: "done", node: <Authorized /> };
  else if (phase === "cancelled") view = { key: "cancelled", node: <Cancelled onUndo={() => setPhase("review")} /> };
  else if (q.isPending) view = { key: "loading", node: <Loading /> };
  else if (q.isError) view = { key: "error", node: <LoadError err={q.error} retry={() => q.refetch()} /> };
  else if (has(q.data.keys, fp, body)) view = { key: "already", node: <Already fp={fp} /> };
  else view = { key: "review", node: <Review k={k} fp={fp} me={me} onDone={() => setPhase("done")} onCancel={() => setPhase("cancelled")} /> };
  return <Swap k={view.key}>{view.node}</Swap>;
}

function Review({ k, fp, me, onDone, onCancel }: { k: WireKey; fp: string; me: Session; onDone: () => void; onCancel: () => void }) {
  const qc = useQueryClient();
  const [label, setLabel] = useState("");
  const labelMax = useSetting("ui.ssh.key_label_max");
  const [error, setError] = useState<{ problem: Problem; signIn?: boolean } | null>(null);

  const authorize = async () => {
    setError(null);
    try {
      // PUT replaces every key: read the list fresh so a key added elsewhere meanwhile stays.
      const now = await shellApi.ssh();
      if (!has(now.keys, fp, authorizedKeysLine(k).split(" ")[1]!)) {
        const keys = await shellApi.setSshKeys([...now.keys.map((x) => x.line), authorizedKeysLine(k, label)].join("\n"));
        qc.setQueryData(sshKey, { ...now, keys });
        onDone();
      } else qc.setQueryData(sshKey, now); // added elsewhere meanwhile: shows "already on your account"
      void qc.invalidateQueries({ queryKey: ["shell", "ssh"] });
    } catch (err) {
      setError(authorizeProblem(err));
    }
  };

  return (
    <form className="flex flex-col" noValidate onSubmit={(e) => e.preventDefault()}>
      <div className="mb-4 flex items-start gap-3">
        <span className="grid size-9 shrink-0 place-items-center rounded-md bg-surface-3 text-fg">
          <KeyRound size={16} strokeWidth={1.9} />
        </span>
        <div className="min-w-0">
          <h2 className="text-base font-medium text-pretty text-fg">Authorize this SSH key?</h2>
          <p className="mt-0.5 text-[13px] text-pretty text-fg-muted">
            An {keyTypeLabel(k)} key tried to connect to Kild's SSH gateway. Authorized, it signs in as you.
          </p>
        </div>
      </div>

      <div className="mb-4 flex flex-col items-center gap-1.5 rounded-lg bg-surface-2 px-4 py-3 text-center shadow-[inset_0_0_0_1px_var(--color-line)]">
        <Print fp={fp} />
        <span className="text-xs text-fg-muted">Check that this matches the fingerprint in your terminal</span>
      </div>

      <dl className="mb-3 grid grid-cols-[88px_minmax(0,1fr)] gap-x-3 gap-y-1.5 text-xs">
        <dt className="text-fg-subtle">Type</dt>
        <dd className="truncate text-fg-muted">
          <span className="text-fg">{keyTypeLabel(k)}</span> · <span className="font-mono">{k.type}</span>
        </dd>
        <dt className="text-fg-subtle">Account</dt>
        <dd className="flex min-w-0 items-center gap-1.5 text-fg-muted">
          <User size={12} className="shrink-0 text-fg-subtle" aria-hidden />
          <span className="truncate text-fg">{me.user.email}</span>
        </dd>
      </dl>

      <Field label="Label" htmlFor="ssh-key-label" hint={label.trim() ? "Saved with the key, so you can tell your keys apart." : "Optional: which computer this is, e.g. the machine's name."} className="mb-3">
        <Input
          id="ssh-key-label"
          placeholder="laptop"
          autoComplete="off"
          spellCheck={false}
          maxLength={labelMax}
          value={label}
          onChange={(e) => setLabel(e.target.value.replace(/[\r\n]+/g, " "))}
          className="h-8 text-[13px]"
        />
      </Field>

      <AnimatePresence initial={false}>
        {error && (
          <motion.div initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} className="overflow-hidden">
            <ProblemCard problem={error.problem} className="mb-3" actions={error.signIn ? <Button size="sm" variant="primary" onClick={() => void qc.setQueryData(qk.session, null)}>Sign in again</Button> : undefined} />
          </motion.div>
        )}
      </AnimatePresence>

      <div className="mb-3 flex gap-2.5 rounded-md bg-warning/10 px-3 py-2 text-xs text-pretty shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]">
        <TriangleAlert size={14} className="mt-0.5 shrink-0 text-warning" aria-hidden />
        <span className="text-fg">Only authorize a key you just tried from your own computer. Someone who sends you this link with their key gets into every service you can reach.</span>
      </div>
      <div className="grid grid-cols-2 gap-2">
        <Button size="lg" icon={Ban} onClick={onCancel}>
          Cancel
        </Button>
        <Button type="submit" size="lg" variant="primary" icon={ShieldCheck} onClick={authorize}>
          Authorize
        </Button>
      </div>
    </form>
  );
}

/** What went wrong while saving, with the fix; 401 offers signing in again. */
function authorizeProblem(err: unknown): { problem: Problem; signIn?: boolean } {
  if (err instanceof ApiError) {
    if (err.status === 401) return { signIn: true, problem: { what: "Your session ended", why: "You were signed out while this page was open, so the key wasn't added.", fix: "Sign in again, then press Authorize." } };
    if (err.status === 422)
      return {
        problem: {
          what: "The server didn't accept this key",
          why: err.detail ?? "It says the key isn't a valid SSH public key.",
          fix: "Copy the whole link from your terminal again. If it keeps failing, make a new key with `ssh-keygen -t ed25519` and connect again.",
        },
      };
    if (err.status === 0) return { problem: { what: err.message, why: err.detail ?? "The request didn't get an answer.", fix: "Check your connection, then press Authorize again. Nothing was changed." } };
    if (err.status >= 500) return { problem: { what: "The server failed to save the key", why: err.detail ?? `It answered ${err.status}. Nothing was changed.`, fix: "Press Authorize again; if it keeps failing, check `kild logs` on the server." } };
  }
  return { problem: problemOf(err) };
}

function LoadError({ err, retry }: { err: unknown; retry: () => void }) {
  const qc = useQueryClient();
  if (err instanceof ApiError && err.status === 401)
    return (
      <Notice
        icon={KeyRound}
        title="Your session ended"
        body="You were signed out while this page was open. Sign in again to authorize the key."
        action={
          <Button size="sm" variant="primary" onClick={() => void qc.setQueryData(qk.session, null)}>
            Sign in again
          </Button>
        }
      />
    );
  const p = problemOf(err);
  return (
    <Notice
      icon={TriangleAlert}
      tone="danger"
      title={err instanceof ApiError && err.status === 0 ? err.message : `Couldn't read your SSH keys: ${p.what}`}
      body={`${p.why} ${p.fix}`}
      action={
        <Button size="sm" icon={RotateCcw} onClick={retry}>
          Try again
        </Button>
      }
    />
  );
}

function Already({ fp }: { fp: string }) {
  return (
    <div className="flex flex-col items-center gap-2 py-2 text-center">
      <span className="mb-1 grid size-10 place-items-center rounded-md bg-surface-2 text-live shadow-pop">
        <ShieldCheck size={18} strokeWidth={1.75} />
      </span>
      <h2 className="text-base font-medium text-fg">This key is already on your account. Connect again.</h2>
      <p className="text-[13px] text-pretty text-fg-muted">
        Run the same <Rich text="`ssh`" /> command again. If it still fails, check that the terminal shows this fingerprint:
      </p>
      <Print fp={fp} size="sm" />
    </div>
  );
}

function Authorized() {
  return (
    <div className="flex flex-col items-center gap-2 py-2 text-center">
      <CheckBurst />
      <h2 className="text-base font-medium text-fg" aria-live="polite">
        Authorized. Connect again.
      </h2>
      <p className="text-[13px] text-pretty text-fg-muted">The same ssh command you ran works now. The key is listed in any service's SSH dialog under Your public keys, where you can remove it.</p>
    </div>
  );
}

function Cancelled({ onUndo }: { onUndo: () => void }) {
  return (
    <Notice
      icon={Ban}
      title="Not authorized. Nothing was added."
      body="The key stays unknown to Kild, so connecting with it keeps failing. You can close this tab."
      action={
        <Button size="sm" icon={RotateCcw} onClick={onUndo}>
          Review the key again
        </Button>
      }
    />
  );
}
