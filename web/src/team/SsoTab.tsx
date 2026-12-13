// Single sign-on (instance admins): providers with their state and a context
// menu (edit, test, copy redirect URI, turn on/off, remove), and the SSO-only
// policy with its break-glass explanation.
import { Copy, FlaskConical, Hash, KeyRound, LifeBuoy, MoreHorizontal, Pencil, Plus, Power, PowerOff, ShieldCheck, Trash2 } from "lucide-react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { copy } from "@/panel/ops";
import { GitHubMark, ProblemCard, problemOf, type Problem } from "@/tokens/parts";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { teamApi, type Discovery, type SsoProviderView, type Workspace } from "./api";
import { deleteProvider, setSsoOnly, toggleProvider } from "./ops";
import { card, Chip, Rows, Section, SkeletonRows } from "./parts";
import { DiscoveryResult, ProviderDialog } from "./ProviderDialog";
import { usePolicy, useProviders } from "./queries";

export function SsoTab({ workspaces }: { workspaces: Workspace[] }) {
  const q = useProviders();
  const pol = usePolicy();
  const [dialog, setDialog] = useState<{ seq: number; edit?: SsoProviderView } | null>(null);
  const [dialogOpen, setDialogOpen] = useState(false);
  const [testing, setTesting] = useState<{ p: SsoProviderView; d?: { ok: Discovery } | { err: Problem } } | null>(null);
  const openDialog = (edit?: SsoProviderView) => {
    setDialog((d) => ({ seq: (d?.seq ?? 0) + 1, edit }));
    setDialogOpen(true);
  };
  const test = async (p: SsoProviderView) => {
    setTesting({ p });
    try {
      setTesting({ p, d: { ok: await teamApi.testProvider(p.id) } });
    } catch (err) {
      setTesting({ p, d: { err: problemOf(err) } });
    }
  };
  const ssoOnly = !!pol.data?.ssoOnly;
  const enabledCount = (q.data ?? []).filter((p) => p.enabled).length;

  return (
    <>
      <Section
        title="Identity providers"
        icon={KeyRound}
        blurb="Any OpenID Connect issuer (Okta, Entra ID, Google, Keycloak, Authentik…) or GitHub through this instance's GitHub App. Sign-in uses PKCE, a nonce and one callback per provider."
        action={
          <Button size="sm" variant="primary" icon={Plus} onClick={() => openDialog()}>
            Add provider
          </Button>
        }
      >
        <div className={card}>
          {q.isPending ? (
            <SkeletonRows n={2} height={60} />
          ) : q.isError ? (
            <div className="p-3">
              <ProblemCard problem={problemOf(q.error)} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />
            </div>
          ) : !q.data.length ? (
            <EmptyState
              icon={KeyRound}
              title="No identity providers"
              body="Add your company's identity provider or GitHub, and people sign in with it instead of a password."
              action={
                <Button size="sm" variant="primary" icon={Plus} onClick={() => openDialog()}>
                  Add provider
                </Button>
              }
            />
          ) : (
            <Rows items={q.data} keyOf={(p) => p.id}>
              {(p) => <ProviderRow p={p} lastOn={ssoOnly && p.enabled && enabledCount === 1} onEdit={() => openDialog(p)} onTest={() => void test(p)} />}
            </Rows>
          )}
        </div>
      </Section>

      <Section title="SSO-only sign-in" icon={ShieldCheck} blurb="Refuse password sign-in for everyone but the owner, so access follows your identity provider (offboarding there removes access here).">
        <div className={cn(card, "p-4")}>
          <div className="flex items-start gap-4">
            <div className="min-w-0 flex-1 text-xs text-pretty text-fg-muted">
              <p className="text-[13px] text-fg">{ssoOnly ? "On: people sign in through an identity provider." : "Off: people may sign in with a password or a provider."}</p>
              <p className="mt-1">You can only turn this on from a browser session that signed in through an enabled provider, which proves it works. If you signed in with a password, sign out and back in with SSO first.</p>
            </div>
            {pol.isPending ? (
              <span className="h-[18px] w-[30px]" />
            ) : (
              <Tip content={!ssoOnly && !enabledCount ? "Add and enable a provider first" : undefined}>
                <span>
                  <Switch checked={ssoOnly} onCheckedChange={(v) => void setSsoOnly(v)} disabled={!ssoOnly && !enabledCount} aria-label="SSO-only sign-in" />
                </span>
              </Tip>
            )}
          </div>
          <div className="mt-3 flex gap-2.5 rounded-md bg-bg/60 p-3 text-2xs text-pretty text-fg-subtle shadow-[0_0_0_1px_var(--color-line)]">
            <LifeBuoy size={14} className="mt-px shrink-0 text-fg-muted" aria-hidden />
            <div>
              <span className="text-fg-muted">Break glass.</span> The owner always keeps a password sign-in for emergencies (each use is audited as auth.break_glass). If the provider is down, run <code className="rounded-[4px] bg-surface-3 px-1 font-mono text-[11px] text-fg select-all">kild sso unlock</code> on the server host to turn SSO-only off. While it's on, the last enabled provider can't be turned off or removed.
            </div>
          </div>
          {pol.data?.updatedAt && <p className="mt-2 text-2xs text-fg-faint">Last changed {new Date(pol.data.updatedAt).toLocaleString()}</p>}
        </div>
      </Section>

      {dialog && <ProviderDialog key={dialog.seq} open={dialogOpen} onClose={() => setDialogOpen(false)} edit={dialog.edit} workspaces={workspaces} />}
      <Dialog open={!!testing} onOpenChange={(o) => !o && setTesting(null)} title={testing ? `Test “${testing.p.name}”` : ""} description="Reads the provider's configuration fresh. Nothing is changed.">
        {testing && (testing.d ? <DiscoveryResult d={testing.d} /> : <SkeletonRows n={2} height={28} />)}
      </Dialog>
    </>
  );
}

function providerMenu(p: SsoProviderView, h: { edit(): void; test(): void }, lastOn: boolean): MenuEntry[] {
  return [
    { kind: "item", label: "Edit…", icon: Pencil, onSelect: h.edit },
    { kind: "item", label: "Test", icon: FlaskConical, onSelect: h.test },
    { kind: "separator" },
    { kind: "item", label: "Copy redirect URI", icon: Copy, onSelect: () => void copy(p.redirectUri, "redirect URI") },
    { kind: "item", label: "Copy id", icon: Hash, onSelect: () => void copy(p.id, "provider id") },
    { kind: "separator" },
    { kind: "item", label: linkOnly(p) ? "Allow sign-in with GitHub…" : p.enabled ? "Turn off" : "Turn on", icon: p.enabled ? PowerOff : Power, disabled: lastOn ? "SSO-only needs it: turn SSO-only off first" : false, onSelect: () => void toggleProvider(p) },
    {
      kind: "item",
      label: "Remove…",
      icon: Trash2,
      danger: true,
      disabled: p.kind === "github" ? "Managed by the GitHub App component: removing the App in Settings → Components removes it" : lastOn ? "SSO-only needs it: turn SSO-only off first" : false,
      onSelect: () => void deleteProvider(p),
    },
  ];
}

/** A GitHub provider with sign-in off: the App's account linking still works (core/sso/github_link.go). */
const linkOnly = (p: SsoProviderView) => p.kind === "github" && !p.enabled;

function ProviderRow({ p, lastOn, onEdit, onTest }: { p: SsoProviderView; lastOn: boolean; onEdit(): void; onTest(): void }) {
  const h = { edit: onEdit, test: onTest };
  const menu = useContextMenu(() => providerMenu(p, h, lastOn));
  const where = p.kind === "github" ? "GitHub App" : (() => {
    try {
      return new URL(p.issuer ?? "").host;
    } catch {
      return p.issuer ?? "";
    }
  })();
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a control
    <div onContextMenu={menu} className={cn("group flex min-h-[60px] items-center gap-3 px-4 py-2.5 transition-opacity duration-300", !p.enabled && !linkOnly(p) && "opacity-60")}>
      <span className="grid size-8 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">{p.kind === "github" ? <GitHubMark size={15} /> : <KeyRound size={15} strokeWidth={1.9} />}</span>
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2 text-[13px] text-fg">
          <span className="truncate">{p.name}</span>
          <Chip>{p.kind === "github" ? "GitHub" : "OIDC"}</Chip>
          {linkOnly(p) ? (
            <Tip content="Members can link their GitHub account for repository access. Sign-in with GitHub is off.">
              <span>
                <Chip>Account linking only</Chip>
              </span>
            </Tip>
          ) : (
            !p.enabled && <Chip>off</Chip>
          )}
        </div>
        <div className="flex min-w-0 items-center gap-1.5 text-2xs text-fg-subtle">
          <span className="shrink-0">{where}</span>
          <span>·</span>
          <span className="tabular">{(p.mappings ?? []).length} mappings</span>
          {!!p.allowedDomains?.length && (
            <>
              <span>·</span>
              <span className="truncate">{p.allowedDomains.join(", ")}</span>
            </>
          )}
          {p.autoCreate && (
            <>
              <span>·</span>
              <span>creates accounts</span>
            </>
          )}
        </div>
      </div>
      <Tip content={lastOn ? "SSO-only needs it: turn SSO-only off first" : linkOnly(p) ? "Allow sign-in with GitHub" : p.enabled ? "Turn off" : "Turn on"}>
        <span>
          <Switch checked={p.enabled} onCheckedChange={() => void toggleProvider(p)} disabled={lastOn} aria-label={p.enabled ? `Turn off ${p.name}` : `Turn on ${p.name}`} />
        </span>
      </Tip>
      <IconButton label="Test" icon={FlaskConical} size="icon-sm" onClick={onTest} />
      <IconButton label="More" icon={MoreHorizontal} size="icon-sm" onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, providerMenu(p, h, lastOn))} />
    </div>
  );
}
