// Git credentials (D306): your own token per git host, which git in your dev
// boxes uses to push (the project's source only gives them a read-only
// credential). Yours in every project; tokens are stored encrypted and never
// shown again, so a row shows the host, username, the token's hint and how
// it is doing (used, never used, or refused by the host: replace it). The
// form below adds one or, for a host you have, replaces it (the button says
// which as you type). Each row's context menu has Replace, Copy host and
// Remove (confirmed); Replace and Remove are also buttons, shown on hover and
// keyboard focus.
//
// Research: GitHub's fine-grained token page (name, expiry, last used, never
// shown again), Eclipse Che's "Personal access tokens" (one token per Git
// provider endpoint, picked by host), Gitpod's Git integrations (per host),
// GitHub Codespaces' docs on pushing to other repositories (a narrow
// fine-grained token with Contents read and write), git-credential(1) (host
// with port, erase on a refused credential), Apple HIG (compact rows,
// context menus mirror visible controls).
import { Check, Copy, ExternalLink, KeyRound, Pencil, Plus, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useImperativeHandle, useRef, useState, type ReactNode, type Ref } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy } from "@/sandboxes/actions";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { devboxesApi, type GitCredential } from "./api";
import { credUse, gitHostOf, newTokenUrl } from "./gitcreds";
import { ErrorText } from "./parts";
import { dropGitCredential, putGitCredential, useGitCredentials } from "./queries";

/** host: prefill the form with it (the dev box's "Add a token" button). */
export function GitCredentialsSheet({ open, onOpenChange, host }: { open: boolean; onOpenChange(o: boolean): void; host?: string }) {
  const q = useGitCredentials();
  const form = useRef<{ edit(host: string): void }>(null);
  return (
    <Sheet
      open={open}
      onOpenChange={onOpenChange}
      title="Git credentials"
      description="Your own token per git host, in every project. Dev boxes clone with the project's read-only credential; git in yours uses these to push. Stored encrypted, never shown again."
    >
      {q.isPending ? (
        <div className="flex flex-col gap-2" aria-busy>
          <Skeleton className="h-12 rounded-md" />
          <Skeleton className="h-40 rounded-md" />
        </div>
      ) : q.error ? (
        <EmptyState icon={KeyRound} title="Couldn't load your git credentials" body={errText(q.error)} action={<Button size="sm" onClick={() => q.refetch()}>Try again</Button>} />
      ) : (
        <div className="flex flex-col gap-6">
          <List items={q.data} onEdit={(h) => form.current?.edit(h)} />
          <CredForm key={host ?? ""} ref={form} items={q.data} initialHost={host} />
        </div>
      )}
    </Sheet>
  );
}

async function removeCred(c: GitCredential) {
  const ok = await confirm({
    title: `Remove your token for ${c.host}?`,
    body: `Pushes from your dev boxes to ${c.host} fail until you add one again. If the token may have leaked, revoke it on ${c.host} too.`,
    confirmLabel: "Remove token",
    danger: true,
  });
  if (!ok) return;
  await toast.promise(devboxesApi.removeGitCredential(c.host), {
    loading: `Removing ${c.host}…`,
    success: () => (dropGitCredential(c.host), { title: `Token for ${c.host} removed` }),
    error: `Couldn't remove ${c.host}`,
  });
}

function List({ items, onEdit }: { items: GitCredential[]; onEdit(host: string): void }) {
  const spring = useSpring("snappy");
  return (
    <section className="flex flex-col gap-1.5">
      <span className="text-xs font-medium text-fg-muted">Yours</span>
      {items.length === 0 && <p className="text-[13px] text-fg-subtle">None yet. Add a token for your repository's host below, and pushes from your dev boxes work at once, even in running ones.</p>}
      <ul className="flex flex-col gap-1" aria-label="Your git credentials">
        <AnimatePresence initial={false}>
          {items.map((c) => (
            <motion.li key={c.host} layout="position" initial={{ opacity: 0, scale: 0.97 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.97 }} transition={spring}>
              <Row c={c} onEdit={onEdit} />
            </motion.li>
          ))}
        </AnimatePresence>
      </ul>
    </section>
  );
}

function Row({ c, onEdit }: { c: GitCredential; onEdit(host: string): void }) {
  const swallow = () => {};
  const entries = (): MenuEntry[] => [
    { kind: "item", label: "Replace token…", icon: Pencil, onSelect: () => onEdit(c.host) },
    { kind: "item", label: "Copy host", icon: Copy, onSelect: () => copy(c.host, "Host") },
    { kind: "separator" },
    { kind: "item", label: "Remove…", icon: Trash2, danger: true, onSelect: () => void removeCred(c).catch(swallow) },
  ];
  const menu = useContextMenu(entries);
  const use = credUse(c);
  return (
    // The row's actions are its buttons (focusable, shown on hover and focus); the context menu repeats them.
    <div onContextMenu={menu} className="group flex h-12 items-center gap-2.5 rounded-md bg-surface-2 pr-1.5 pl-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
      <KeyRound size={14} className={cn("shrink-0", c.rejectedAt ? "text-danger" : "text-fg-subtle")} />
      <span className="min-w-0 flex-1">
        <span className="block truncate font-mono text-[13px] text-fg">{c.host}</span>
        <span className="block truncate text-2xs text-fg-subtle">
          {c.username || "x-access-token"} · <span className="font-mono">{c.hint}</span>
        </span>
      </span>
      {/* One fixed-width slot: the state and the hover actions swap in place, nothing moves. */}
      <span className="relative grid h-8 w-40 shrink-0 place-items-center justify-items-end">
        <span
          className={cn(
            "col-start-1 row-start-1 truncate text-2xs transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out group-focus-within:-translate-y-0.5 group-focus-within:opacity-0 group-hover:-translate-y-0.5 group-hover:opacity-0",
            { danger: "text-danger", muted: "text-fg-muted", subtle: "text-fg-subtle" }[use.tone],
          )}
        >
          {use.text}
        </span>
        <span className="col-start-1 row-start-1 flex translate-y-0.5 gap-0.5 opacity-0 transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out group-focus-within:translate-y-0 group-focus-within:opacity-100 group-hover:translate-y-0 group-hover:opacity-100 [@media(hover:none)]:translate-y-0 [@media(hover:none)]:opacity-100">
          <IconButton label={`Replace the token for ${c.host}`} size="icon-sm" variant="ghost" icon={Pencil} onClick={() => onEdit(c.host)} />
          <IconButton label={`Remove ${c.host}`} size="icon-sm" variant="ghost" icon={Trash2} onClick={() => removeCred(c).catch(swallow)} />
        </span>
      </span>
    </div>
  );
}

function CredForm({ items, initialHost, ref }: { items: GitCredential[]; initialHost?: string; ref: Ref<{ edit(host: string): void }> }) {
  const [host, setHost] = useState(initialHost ?? "");
  const [username, setUsername] = useState(() => items.find((c) => c.host === initialHost)?.username ?? "");
  const [token, setToken] = useState("");
  const [error, setError] = useState<{ field: "host" | "token" | "form"; text: ReactNode } | null>(null);
  const [saved, setSaved] = useState<string | null>(null);
  const tokenInput = useRef<HTMLInputElement>(null);
  const spring = useSpring("bouncy");

  const parsed = host.trim() ? gitHostOf(host) : null;
  const normal = parsed && "host" in parsed ? parsed.host : null;
  const existing = normal ? items.find((c) => c.host === normal) : undefined;
  const tokenUrl = normal ? newTokenUrl(normal) : null;

  // Replace from a row: fill host and username, then the token is the only thing left to type.
  useImperativeHandle(ref, () => ({
    edit: (h) => {
      setHost(h);
      setUsername(items.find((c) => c.host === h)?.username ?? "");
      setToken("");
      setError(null);
      requestAnimationFrame(() => tokenInput.current?.focus());
    },
  }));

  const save = async () => {
    setError(null);
    if (!parsed) return setError({ field: "host", text: "Which host? Like github.com." });
    if ("error" in parsed) return setError({ field: "host", text: parsed.error });
    if (!token.trim()) return setError({ field: "token", text: `Paste a personal access token from ${parsed.host} with write access.` });
    if (/[\r\n]/.test(token.trim())) return setError({ field: "token", text: "The token has a line break in it. Paste it again as one line." });
    try {
      const c = await devboxesApi.setGitCredential({ host: parsed.host, username: username.trim() || undefined, token: token.trim() });
      putGitCredential(c);
      setToken("");
      setSaved(c.host);
      setTimeout(() => setSaved((s) => (s === c.host ? null : s)), 1600);
      toast({ title: existing ? `Token for ${c.host} replaced` : `Token for ${c.host} saved`, description: "Git in your dev boxes pushes with it now, running ones too." });
    } catch (e) {
      setError({ field: "form", text: <ErrorText error={e} /> });
    }
  };

  return (
    <section className="flex flex-col gap-3">
      <span className="text-xs font-medium text-fg-muted">{existing ? `Replace the token for ${existing.host}` : "Add a token"}</span>
      <form
        className="flex flex-col gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        <div className="grid grid-cols-[1fr_10rem] gap-2">
          <Field
            label="Host"
            error={error?.field === "host" ? error.text : undefined}
            hint={existing ? `You have one (${existing.hint}): saving replaces it.` : "As in the repository's HTTPS address."}
          >
            <Input aria-label="Git host" mono spellCheck={false} autoComplete="off" value={host} placeholder="github.com" onChange={(e) => setHost(e.target.value)} />
          </Field>
          <Field label="Username" hint="Optional on GitHub and GitLab.">
            <Input aria-label="Username on the host" spellCheck={false} autoComplete="off" value={username} placeholder="x-access-token" onChange={(e) => setUsername(e.target.value)} />
          </Field>
        </div>
        <Field
          label="Token"
          error={error?.field === "token" ? error.text : undefined}
          hint={
            tokenUrl ? (
              <a href={tokenUrl} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1 text-accent hover:underline">
                Create one on {normal} <ExternalLink size={11} />
              </a>
            ) : (
              "A personal access token with write access to the repositories you push to."
            )
          }
        >
          <Input
            ref={tokenInput}
            aria-label="Personal access token"
            type="password"
            mono
            spellCheck={false}
            autoComplete="off"
            data-1p-ignore
            value={token}
            placeholder={existing ? "Paste the new token" : "ghp_…, glpat-…"}
            onChange={(e) => setToken(e.target.value)}
          />
        </Field>
        <div className="flex items-center justify-end gap-3">
          <div role="alert" className="min-h-4 flex-1 text-2xs leading-4 text-pretty text-danger">
            {error?.field === "form" && error.text}
          </div>
          <Button variant="primary" size="sm" icon={existing ? Pencil : Plus} onClick={save}>
            {existing ? "Replace" : "Save"}
          </Button>
          <button type="submit" hidden aria-label={existing ? "Replace" : "Save"} />
          {/* The saved tick has its own slot: it springs in and out without moving the button. */}
          <span className="grid size-4 place-items-center" aria-hidden={!saved}>
            <AnimatePresence>
              {saved && (
                <motion.span key="ok" initial={{ scale: 0.5, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: 0.5, opacity: 0 }} transition={spring}>
                  <Check size={14} className="text-live" aria-label="Saved" />
                </motion.span>
              )}
            </AnimatePresence>
          </span>
        </div>
      </form>
    </section>
  );
}
