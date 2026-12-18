// Settings › Forge sources: GitLab, Gitea/Forgejo and plain git (g/gitlab,
// g/gitea, g/git). Add one, copy its webhook address, sign it in with OAuth
// (or keep the token in its settings), and make an SSH deploy key for g/git.
// Instances are ordinary components: their settings open on the component page.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Copy, GitBranch, KeyRound, LogIn, LogOut, Plus, Settings2, Webhook } from "lucide-react";
import { motion } from "motion/react";
import { useState } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { ComponentInstance } from "@/api/types";
import { call } from "@/imports/http";
import { useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { componentStateLabel, componentTone } from "@/screens/component-state";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { componentsQuery } from "@/settings/components-card";
import { useGitHubSources } from "./queries";

const KINDS = [
  { component: "g/gitlab", label: "GitLab", oauth: true },
  { component: "g/gitea", label: "Gitea or Forgejo", oauth: true },
  { component: "g/git", label: "Git (HTTPS or SSH)", oauth: false },
] as const;

interface OAuthStatus {
  enabled: boolean;
  connected: boolean;
  login: string;
}

export function ForgeSourcesSection() {
  const { data, error, isPending } = useQuery(componentsQuery);
  const spring = useSpring("snappy");
  const navigate = useNavigate();
  const qc = useQueryClient();
  const [key, setKey] = useState<{ privateKey: string; publicKey: string } | null>(null);
  const forges = (data ?? []).filter((c) => KINDS.some((k) => k.component === c.component));
  const add = async (component: string, label: string) => {
    try {
      const c = await api.createComponent({ component, name: label });
      await qc.invalidateQueries({ queryKey: qk.components });
      void navigate({ to: "/components/$id", params: { id: c.id }, hash: "configure" });
    } catch (e) {
      toast({ tone: "danger", title: `Couldn't add ${label}`, description: errorText(e) });
    }
  };
  const makeKey = async () => {
    try {
      setKey(await call<{ privateKey: string; publicKey: string }>("/v1/sources/deploy-keys", { method: "POST" }));
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't make a deploy key", description: errorText(e) });
    }
  };
  return (
    <div className="flex flex-col gap-3 px-4 py-3.5">
      <div className="flex items-center gap-2">
        <p className="min-w-0 flex-1 text-xs text-fg-muted">Deploy from GitLab, Gitea, Forgejo or any git server. Pushes arrive by webhook; plain git is polled.</p>
        <Button size="xs" variant="ghost" icon={KeyRound} onClick={makeKey}>
          Deploy key
        </Button>
        <DropdownMenu
          trigger={
            <Button size="xs" icon={Plus}>
              Add source
            </Button>
          }
          entries={KINDS.map((k) => ({ kind: "item", label: k.label, icon: GitBranch, onSelect: () => void add(k.component, k.label) }))}
        />
      </div>
      {error ? (
        <p className="text-xs text-danger">Couldn't list the sources: {errorText(error)}</p>
      ) : isPending ? (
        <Skeleton className="h-9 w-full" />
      ) : forges.length === 0 ? (
        <p className="text-xs text-fg-subtle">None yet. Add one, paste a token (or set up OAuth) in its settings, then add the webhook on the forge.</p>
      ) : (
        <motion.ul initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} transition={spring} className="flex flex-col gap-0.5">
          {forges.map((c) => (
            <ForgeRow key={c.id} c={c} oauth={KINDS.find((k) => k.component === c.component)?.oauth ?? false} />
          ))}
        </motion.ul>
      )}
      <Dialog
        open={!!key}
        onOpenChange={(o) => !o && setKey(null)}
        title="SSH deploy key"
        description="Kild keeps no copy. Add the public key to the repository as a read-only deploy key, and paste the private key into the g/git source's SSH private key field."
      >
        {key && (
          <div className="flex flex-col gap-3">
            <KeyBlock label="Public key (add it on the git host)" value={key.publicKey} />
            <KeyBlock label="Private key (paste it into the source)" value={key.privateKey} />
          </div>
        )}
      </Dialog>
    </div>
  );
}

function KeyBlock({ label, value }: { label: string; value: string }) {
  return (
    <div>
      <div className="mb-1 flex items-center justify-between text-xs text-fg-muted">
        {label}
        <Button size="xs" variant="ghost" icon={Copy} onClick={() => void copy(value, "key")}>
          Copy
        </Button>
      </div>
      <pre className="max-h-40 overflow-auto rounded-md bg-surface-2 p-2.5 font-mono text-[11px] leading-4 break-all whitespace-pre-wrap text-fg-muted">{value}</pre>
    </div>
  );
}

function ForgeRow({ c, oauth }: { c: ComponentInstance; oauth: boolean }) {
  const navigate = useNavigate();
  const qc = useQueryClient();
  const status = useQuery({
    queryKey: ["sources", "oauth", c.id],
    queryFn: () => call<OAuthStatus>(`/v1/sources/${encodeURIComponent(c.id)}/oauth`),
    enabled: oauth && c.state === "serving",
    retry: false,
  });
  const base = useGitHubSources().data?.publicUrl || location.origin; // build.webhook_url, else build.public_url (D141)
  const hook = `${base}/webhooks/${c.id}`;
  const configure = () => void navigate({ to: "/components/$id", params: { id: c.id }, hash: "configure" });
  const signIn = async () => {
    try {
      const { url } = await call<{ url: string }>(`/v1/sources/${encodeURIComponent(c.id)}/oauth/start`, { method: "POST" });
      location.assign(url);
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't start signing in", description: errorText(e) });
    }
  };
  const signOut = async () => {
    try {
      await call(`/v1/sources/${encodeURIComponent(c.id)}/oauth/forget`, { method: "POST" });
      await qc.invalidateQueries({ queryKey: ["sources", "oauth", c.id] });
      toast({ title: `${c.name} signed out`, description: "Revoke the application on the forge too if it should lose access now." });
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't sign out", description: errorText(e) });
    }
  };
  const s = status.data;
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy webhook address", icon: Webhook, onSelect: () => void copy(hook, "webhook address") },
    { kind: "item", label: "Configure…", icon: Settings2, onSelect: configure },
    ...(oauth
      ? [
          { kind: "separator" as const },
          s?.connected
            ? { kind: "item" as const, label: "Sign out", icon: LogOut, onSelect: () => void signOut() }
            : { kind: "item" as const, label: "Sign in with OAuth", icon: LogIn, disabled: !s?.enabled && "Add an OAuth application's id and secret in its settings first", onSelect: () => void signIn() },
        ]
      : []),
  ]);
  return (
    <li>
      <div onContextMenu={menu} className="flex h-9 items-center gap-2.5 rounded-sm px-2 text-[13px] hover:bg-tint/[0.04]">
      <Tip content={componentStateLabel(c.state, c.enabled)}>
        <span className="size-2 shrink-0 rounded-full" style={{ background: `var(--color-${componentTone(c.state)})` }} aria-label={componentStateLabel(c.state, c.enabled)} />
      </Tip>
      <span className="min-w-0 truncate text-fg">{c.name}</span>
      <span className="truncate font-mono text-[11px] text-fg-faint">{c.component}</span>
      {s?.connected && <span className="truncate text-xs text-fg-subtle">as {s.login || "OAuth"}</span>}
      <span className="ml-auto flex items-center gap-1">
        {c.component !== "g/git" && (
          <Button size="xs" variant="ghost" icon={Webhook} onClick={() => void copy(hook, "webhook address")}>
            Webhook
          </Button>
        )}
        {oauth && s?.enabled && !s.connected && (
          <Button size="xs" variant="ghost" icon={LogIn} onClick={signIn}>
            Sign in
          </Button>
        )}
        <Button size="xs" variant="ghost" icon={Settings2} onClick={configure}>
          Configure
        </Button>
      </span>
      </div>
    </li>
  );
}
