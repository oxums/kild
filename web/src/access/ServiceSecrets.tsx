// A service's own access secrets, saved at once (not staged): the shared
// password (set, change, remove with confirmation) and machine tokens (made
// with a name, the value shown once with a copy button, as Cloudflare shows
// a service token's secret once; deleted with confirmation).
import { useQueryClient } from "@tanstack/react-query";
import { Bot, KeyRound, Plus, Trash2, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import { Field, Input } from "@/ui/input";
import { toast } from "@/ui/toast";
import { accessApi, accessKey, type AccessView, type TokenCreated } from "./api";

const MIN_PASSWORD = 8;
const MAX_PASSWORD = 200;

function useSetView(resourceId: string) {
  const qc = useQueryClient();
  return (v: AccessView) => qc.setQueryData(accessKey.view(resourceId), v);
}

export function PasswordControl({ resourceId, view, readOnly }: { resourceId: string; view: AccessView; readOnly?: string | false }) {
  const set = useSetView(resourceId);
  const [editing, setEditing] = useState(false);
  const [pw, setPw] = useState("");
  const [error, setError] = useState<string | null>(null);
  const has = view.status.hasPassword;
  const short = pw.length > 0 && pw.length < MIN_PASSWORD;

  const save = async () => {
    if (pw.length < MIN_PASSWORD) return setError(`At least ${MIN_PASSWORD} characters.`);
    setError(null);
    try {
      set(await accessApi.setPassword(resourceId, pw));
      setPw("");
      setEditing(false);
      toast({ tone: "success", title: has ? "Password changed" : "Password set", description: "Visitors who signed in with the old one stay signed in until their session ends; Sign everyone out ends them now." });
    } catch (e) {
      setError(errorText(e));
    }
  };
  const remove = async () => {
    if (!(await confirm({ title: "Remove the shared password?", body: "Nobody can sign in with a password until you set a new one. Visitors already signed in stay in until their session ends.", confirmLabel: "Remove", danger: true })))
      return;
    try {
      set(await accessApi.removePassword(resourceId));
      toast({ tone: "success", title: "Password removed" });
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't remove the password", description: errorText(e) });
    }
  };

  if (has && !editing)
    return (
      <div className="flex h-8 items-center gap-2 text-xs">
        <KeyRound size={12} className="text-fg-subtle" aria-hidden />
        <span className="flex-1 text-fg-muted">Set {view.status.passwordSetAt ? ago(view.status.passwordSetAt) : ""}</span>
        <Button size="xs" variant="ghost" disabled={!!readOnly} onClick={() => setEditing(true)}>
          Change…
        </Button>
        <Button size="xs" variant="ghost" disabled={!!readOnly} onClick={remove} className="hover:not-disabled:text-danger">
          Remove…
        </Button>
      </div>
    );

  return (
    <div className="flex flex-col gap-1">
      {!has && (
        <p className="flex items-center gap-1.5 text-2xs text-warning">
          <TriangleAlert size={11} aria-hidden /> No password yet: set one, or nobody gets in this way.
        </p>
      )}
      <Field hint={`${MIN_PASSWORD} to ${MAX_PASSWORD} characters. Saved now, sealed; it is never shown again.`} error={error ?? (short ? `At least ${MIN_PASSWORD} characters.` : null)}>
        {/* One field and no submit button: Enter submits (implicit submission), the button runs the same save with its busy state. */}
        <form
          className="flex gap-1.5"
          onSubmit={(e) => {
            e.preventDefault();
            void save();
          }}
        >
          <Input type="password" aria-label="Shared password" autoComplete="new-password" maxLength={MAX_PASSWORD} disabled={!!readOnly} value={pw} onChange={(e) => setPw(e.target.value)} placeholder={has ? "New password" : "Shared password"} className="flex-1" />
          {editing && (
            <Button size="sm" variant="ghost" type="button" onClick={() => (setEditing(false), setPw(""), setError(null))}>
              Cancel
            </Button>
          )}
          <Button size="sm" type="button" disabled={!!readOnly || pw.length < MIN_PASSWORD} onClick={save}>
            {has ? "Change" : "Set"}
          </Button>
        </form>
      </Field>
    </div>
  );
}

export function TokensControl({ resourceId, view, readOnly, tcp }: { resourceId: string; view: AccessView; readOnly?: string | false; /** For kild-tcp, not HTTP requests. */ tcp?: boolean }) {
  const set = useSetView(resourceId);
  const qc = useQueryClient();
  const [name, setName] = useState("");
  const [made, setMade] = useState<TokenCreated | null>(null);
  const [error, setError] = useState<string | null>(null);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const tokens = view.status.tokens ?? [];

  const create = async () => {
    const n = name.trim();
    if (!n) return;
    setError(null);
    try {
      const t = await accessApi.createToken(resourceId, n);
      setMade(t);
      setName("");
      void qc.invalidateQueries({ queryKey: accessKey.view(resourceId) });
      toast({ tone: "success", title: `Token “${t.token.name}” created`, description: "Copy it now: Kild keeps only its hash." });
    } catch (e) {
      setError(errorText(e));
    }
  };
  const remove = async (id: string, label: string) => {
    if (!(await confirm({ title: `Delete the token “${label}”?`, body: tcp ? "kild-tcp connections opened with it end, and it opens no new ones." : "Programs that send it get 401 from the next request.", confirmLabel: "Delete", danger: true }))) return;
    try {
      set(await accessApi.deleteToken(resourceId, id));
      toast({ tone: "success", title: `Token “${label}” deleted` });
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't delete the token", description: errorText(e) });
    }
  };

  return (
    <div className="flex flex-col gap-2">
      <AnimatePresence initial={false}>
        {made && (
          <motion.div
            key="made"
            initial={{ opacity: 0, scale: reduce ? 1 : 0.96, height: 0 }}
            animate={{ opacity: 1, scale: 1, height: "auto" }}
            exit={{ opacity: 0, height: 0, transition: { duration: 0.15 } }}
            transition={spring}
            className="overflow-hidden"
          >
            <div className="flex flex-col gap-1.5 rounded-sm bg-live/8 p-2 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-live)_35%,transparent)]">
              <p className="text-2xs text-fg-muted">Copy “{made.token.name}” now. It is not shown again; {tcp ? "give it to kild-tcp as KILD_TCP_TOKEN" : "send it as Authorization: Bearer <token>"}.</p>
              <div className="flex h-8 items-center gap-1 rounded-xs bg-surface-2 pr-1 pl-2 shadow-[0_0_0_1px_var(--color-line)]">
                <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg select-all">{made.value}</span>
                <CopyButton text={made.value} what="token" />
              </div>
              <Button size="xs" variant="ghost" className="self-end" onClick={() => setMade(null)}>
                I copied it
              </Button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
      {tokens.length > 0 && (
        <ul className="overflow-hidden rounded-sm bg-surface shadow-[0_0_0_1px_var(--color-line)]">
          <AnimatePresence initial={false}>
            {tokens.map((t) => (
              <motion.li
                key={t.id}
                initial={{ height: 0, opacity: 0 }}
                animate={{ height: "auto", opacity: 1 }}
                exit={{ height: 0, opacity: 0, x: reduce ? 0 : -8 }}
                transition={spring}
                className="overflow-hidden border-b border-line/60 last:border-b-0"
                onContextMenu={(e) =>
                  openContextMenu(e, [
                    { kind: "item", label: "Copy name", onSelect: () => void navigator.clipboard.writeText(t.name) },
                    { kind: "separator" },
                    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: readOnly || false, onSelect: () => void remove(t.id, t.name) },
                  ])
                }
              >
                <div className="flex h-8 items-center gap-2 pr-1 pl-2.5 text-xs">
                  <Bot size={12} className="shrink-0 text-fg-subtle" aria-hidden />
                  <span className="min-w-0 flex-1 truncate font-mono">{t.name}</span>
                  <span className="shrink-0 text-2xs text-fg-subtle">{t.lastUsedAt ? `used ${ago(t.lastUsedAt)}` : `made ${ago(t.createdAt)}`}</span>
                  <IconButton size="icon-sm" label={`Delete ${t.name}…`} icon={Trash2} disabled={!!readOnly} onClick={() => remove(t.id, t.name)} className="hover:not-disabled:text-danger" />
                </div>
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}
      <Field hint={tokens.length ? undefined : "No tokens yet. Name one after what uses it."} error={error}>
        {/* One field and no submit button: Enter submits (implicit submission), the button runs the same save with its busy state. */}
        <form
          className="flex gap-1.5"
          onSubmit={(e) => {
            e.preventDefault();
            void create();
          }}
        >
          <Input aria-label="Token name" mono maxLength={64} disabled={!!readOnly} value={name} onChange={(e) => setName(e.target.value)} placeholder="ci-smoke-tests" className="flex-1" />
          <Button size="sm" type="button" icon={Plus} disabled={!!readOnly || !name.trim()} onClick={create}>
            New token
          </Button>
        </form>
      </Field>
    </div>
  );
}
