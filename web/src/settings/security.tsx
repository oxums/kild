// Settings › Security: the master key's recovery copy and its rotation
// (docs/11-platform-core.md "Secrets at rest"). Owner only; everyone else gets
// the reason instead of the controls.
//
// Both actions re-ask for the password (step-up authentication, as GitHub's
// "sudo mode" does before sensitive settings). Rotation is a danger
// confirmation first (NN/g: confirm only what is risky, and name the
// consequence), then the password, then the new key with the same "I saved
// it" requirement as setup, because the old key stops working.
import { useQuery } from "@tanstack/react-query";
import { Download, KeyRound, Link2, Lock, RefreshCw, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState, useSyncExternalStore, type MouseEvent, type ReactNode } from "react";
import { api, ApiError } from "@/api/api";
import { sessionQuery } from "@/api/queries";
import type { RecoveryKey } from "@/api/types";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { PasswordField, problemOf, retype, useShake } from "@/screens/fields";
import { RecoveryCode, SavedCheck } from "@/screens/recovery-key";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import type { MenuEntry } from "@/ui/menu-types";

// ---- the dialog, openable from anywhere (palette, menus, this screen) ----

type Mode = "reveal" | "rotate";
let request: { mode: Mode; id: number } | null = null;
let seq = 0;
const listeners = new Set<() => void>();
const set = (r: typeof request) => {
  request = r;
  listeners.forEach((f) => f());
};

/** Password, then the recovery key with Download / Copy. */
export function openRecoveryKey() {
  set({ mode: "reveal", id: ++seq });
}

/** Danger confirmation, password, then the new key (must be confirmed saved). */
export async function rotateMasterKey() {
  const ok = await confirm({
    title: "Rotate the master key?",
    body: "Kild makes a new master key and re-encrypts every project's data key with it, without a restart. Your current recovery key stops working, so you'll save the new one next.",
    confirmLabel: "Continue",
    danger: true,
  });
  if (ok) set({ mode: "rotate", id: ++seq });
}

export function useIsOwner() {
  return useQuery(sessionQuery).data?.user.role === "owner";
}

/** Mounted once in the signed-in shell. */
export function RecoveryKeyDialogHost() {
  const r = useSyncExternalStore(
    (f) => {
      listeners.add(f);
      return () => listeners.delete(f);
    },
    () => request,
  );
  // Keep the last request rendered while the dialog animates out.
  const [last, setLast] = useState(r);
  if (r && r !== last) setLast(r);
  const shown = r ?? last;
  if (!shown) return null;
  return <RecoveryKeyDialog key={shown.id} mode={shown.mode} open={r === shown} onClose={() => set(null)} />;
}

function errorFor(e: unknown): string {
  if (e instanceof ApiError) {
    if (e.code === "wrong_password") return "That password isn't right.";
    if (e.status === 429) {
      const s = e.retryAfter ?? 60;
      return `Too many attempts. Try again in ${s < 90 ? `${s} seconds` : `${Math.ceil(s / 60)} minutes`}.`;
    }
    if (e.code === "owner_only") return "Only the instance owner can do this.";
  }
  const p = problemOf(e);
  return p.detail ? `${p.title}: ${p.detail}` : p.title;
}

function RecoveryKeyDialog({ mode, open, onClose }: { mode: Mode; open: boolean; onClose(): void }) {
  const email = useQuery(sessionQuery).data?.user.email ?? "";
  const [password, setPassword] = useState("");
  const [error, setError] = useState<string>();
  const [shake, setShake] = useState(0);
  const [rk, setRk] = useState<(RecoveryKey & { rewrapped?: number }) | null>(null);
  const [saved, setSaved] = useState(false);
  const [shaking, shakeForm] = useShake();
  const input = useRef<HTMLInputElement>(null);
  const spring = useSpring("gentle");
  const reduce = useReduce();
  const rotate = mode === "rotate";
  // A rotated key must be confirmed saved: the old one no longer works.
  const mustConfirm = rotate && !!rk && !saved;

  const submit = async (e: MouseEvent) => {
    e.preventDefault();
    if (!password) return setError("Enter your password.");
    try {
      setRk(rotate ? await api.rotateMasterKey(password) : await api.revealRecoveryKey(password));
      setPassword("");
      setError(undefined);
    } catch (err) {
      setError(errorFor(err));
      shakeForm();
      retype(input.current);
    }
  };
  const close = () => {
    if (mustConfirm) return setShake((n) => n + 1);
    setRk(null); // the key leaves memory with the dialog
    onClose();
  };

  const title = rk ? (rotate ? "Save your new recovery key" : "Your recovery key") : rotate ? "Rotate the master key" : "Download your recovery key";
  const description = rk
    ? rotate
      ? `New master key in place${rk.rewrapped !== undefined ? `, ${rk.rewrapped} project ${rk.rewrapped === 1 ? "key" : "keys"} re-encrypted` : ""}. The old recovery key no longer works.`
      : "It decrypts every secret on this instance. Keep it offline, in a password manager or on paper."
    : "Enter your password to continue. Every time the key is shown or changed, it is recorded in the event log.";

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      title={title}
      description={description}
      size="sm"
      initialFocus={input}
      footer={
        rk ? (
          <Button variant="primary" disabled={mustConfirm} onClick={close}>
            Done
          </Button>
        ) : (
          <>
            <Button variant="ghost" onClick={close}>
              Cancel
            </Button>
            <Button type="submit" form="recovery-key" variant={rotate ? "danger" : "primary"} onClick={submit}>
              {rotate ? "Rotate key" : "Show key"}
            </Button>
          </>
        )
      }
    >
      <AnimatePresence mode="popLayout" initial={false}>
        <motion.div
          key={rk ? "code" : "password"}
          initial={{ opacity: 0, scale: reduce ? 1 : 0.98, filter: reduce ? "none" : "blur(4px)" }}
          animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
          exit={{ opacity: 0, scale: reduce ? 1 : 0.98, filter: reduce ? "none" : "blur(4px)" }}
          transition={spring}
        >
          {rk ? (
            <div className="flex flex-col gap-3">
              <RecoveryCode rk={rk} />
              {rotate && <SavedCheck checked={saved} onChange={setSaved} shake={shake} />}
            </div>
          ) : (
            <form id="recovery-key" noValidate {...shaking}>
              {/* Lets password managers fill the right account (Chrome's "password forms" guidance). */}
              <input type="text" name="username" autoComplete="username" value={email} readOnly hidden />
              <PasswordField ref={input} id="security-password" label="Password" autoComplete="current-password" value={password} onChange={setPassword} error={error} />
            </form>
          )}
        </motion.div>
      </AnimatePresence>
    </Dialog>
  );
}

// ---- the Settings section ----

export function SecuritySection() {
  const owner = useIsOwner();
  if (!owner)
    return (
      <div className="flex min-h-14 items-center gap-3 px-4 py-3">
        <span className="grid size-7 shrink-0 place-items-center rounded-full bg-surface-3 text-fg-muted">
          <Lock size={13} />
        </span>
        <p className="text-xs text-pretty text-fg-subtle">
          The master key that encrypts every secret belongs to the instance owner. Only they can download its recovery copy or rotate it.
        </p>
      </div>
    );
  return (
    <>
      <ActionRow
        icon={KeyRound}
        title="Recovery key"
        description="A copy of the master key, which decrypts every secret on this instance. Download it again if you lost yours."
        action={
          <Button size="sm" icon={Download} onClick={openRecoveryKey}>
            Download again…
          </Button>
        }
      />
      <div className="mx-4 h-px bg-line" />
      <ActionRow
        icon={RefreshCw}
        title="Rotate master key"
        description="Makes a new master key and re-encrypts every project's data key with it. Do this if the recovery key may have leaked."
        action={
          <Button size="sm" variant="outline" className="text-danger" onClick={() => void rotateMasterKey()}>
            Rotate…
          </Button>
        }
      />
    </>
  );
}

const securityMenu = (): MenuEntry[] => [
  { kind: "item", label: "Download recovery key again…", icon: Download, onSelect: openRecoveryKey },
  { kind: "item", label: "Rotate master key…", icon: RefreshCw, danger: true, onSelect: () => void rotateMasterKey() },
  { kind: "separator" },
  { kind: "item", label: "Copy link to this setting", icon: Link2, onSelect: () => void copy(`${location.origin}/settings?q=recovery`, "link") },
];

function ActionRow({ icon: Icon, title, description, action }: { icon: LucideIcon; title: string; description: string; action: ReactNode }) {
  const menu = useContextMenu(securityMenu);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button or a palette action
    <div onContextMenu={menu} className="flex min-h-14 items-center gap-4 px-4 py-2.5">
      <span className="grid size-7 shrink-0 place-items-center rounded-full bg-surface-3 text-fg-muted">
        <Icon size={13} />
      </span>
      <div className="min-w-0 flex-1">
        <p className="text-[13px] text-fg">{title}</p>
        <p className="mt-0.5 text-xs text-pretty text-fg-subtle">{description}</p>
      </div>
      {action}
    </div>
  );
}
