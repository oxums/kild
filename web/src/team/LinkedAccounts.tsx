// How you sign in: your password (D435), then every enabled provider, connected or not.
// Connect is a full page trip through the provider (link=true), unlink
// confirms (the server refuses when it's your only way in).
import { useQuery } from "@tanstack/react-query";
import { KeyRound, Layers, Link2, LogOut, RectangleEllipsis, Unlink } from "lucide-react";
import { sessionQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { usePasswordOff } from "@/password/ChangeDialog";
import { dialog } from "@/password/logic";
import { mayLeave } from "@/peers/signin/again";
import { disconnect, signOutElsewhere } from "@/peers/signin/ops";
import { fullDate } from "@/tokens/logic";
import { GitHubMark, ProblemCard, problemOf } from "@/tokens/parts";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Tip } from "@/ui/tooltip";
import { ssoStartUrl } from "./logic";
import { unlinkIdentity } from "./ops";
import { card, Chip, Rows, Section, SkeletonRows } from "./parts";
import { useIdentities, useSsoOptions } from "./queries";

const row = "flex min-h-[52px] items-center gap-3 px-4 py-2";
const badge = "grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted";

function PasswordRow() {
  const has = useQuery(sessionQuery).data?.hasPassword !== false;
  const off = usePasswordOff();
  const label = has ? "Change…" : "Set a password…";
  const menu = useContextMenu(() => [
    { kind: "item", label: has ? "Change your password…" : label, icon: RectangleEllipsis, disabled: off, onSelect: dialog.open },
    { kind: "separator" },
    { kind: "item", label: "Sign out everywhere else…", icon: LogOut, danger: true, onSelect: () => void signOutElsewhere() },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; its entries are also a button and in the palette
    <div onContextMenu={menu} className={row}>
      <span className={badge}>
        <RectangleEllipsis size={14} strokeWidth={1.9} />
      </span>
      <div className="min-w-0 flex-1">
        <div className="text-[13px] text-fg">Password</div>
        <div className="truncate text-2xs text-fg-subtle">{off || (has ? "Lets you in with your email" : "You have none yet")}</div>
      </div>
      <Button size="sm" disabled={!!off} onClick={dialog.open}>
        {label}
      </Button>
    </div>
  );
}

export function LinkedAccounts({ returnTo = "/team?section=account" }: { returnTo?: string }) {
  const opts = useSsoOptions();
  const ids = useIdentities();
  const providers = opts.data?.providers ?? [];
  const err = opts.error ?? ids.error;
  // The main instance (D388) is connected on the way in, from the sign-in page, so it has no Connect button here.
  const main = opts.data?.main;
  const all = [...(main || ids.data?.some((i) => i.providerId === "main") ? [{ id: "main", name: main ?? "The main instance", kind: "main" }] : []), ...providers];
  // Linked identities of providers that were turned off stay listed, so they can still be unlinked.
  const rows = [...all.map((p) => ({ id: p.id, name: p.name, kind: p.kind, on: true })), ...(ids.data ?? []).filter((i) => !all.some((p) => p.id === i.providerId)).map((i) => ({ id: i.providerId, name: "Turned-off provider", kind: "", on: false }))];
  const connect = async (id: string) => void ((await mayLeave()) && location.assign(ssoStartUrl(id, returnTo, true)));

  return (
    <Section title="Ways to sign in" icon={Link2} blurb="Your password and the accounts you connected. A connected GitHub account also lets Kild act as you in the repository picker.">
      <div className={cn(card, "mb-3")}>
        <PasswordRow />
      </div>
      <div className={card}>
        {opts.isPending || ids.isPending ? (
          <SkeletonRows n={2} />
        ) : err ? (
          <div className="p-3">
            <ProblemCard problem={problemOf(err)} actions={<Button size="sm" onClick={() => (void opts.refetch(), void ids.refetch())}>Retry</Button>} />
          </div>
        ) : !rows.length ? (
          <p className="grid h-20 place-items-center px-4 text-center text-xs text-fg-subtle">No identity providers are set up on this instance. An admin can add one under Team → Single sign-on.</p>
        ) : (
          <Rows items={rows} keyOf={(r) => r.id}>
            {(r) => {
              const linked = ids.data?.find((i) => i.providerId === r.id);
              return (
                <div className={row}>
                  <span className={badge}>{r.kind === "github" ? <GitHubMark size={14} /> : r.kind === "main" ? <Layers size={14} strokeWidth={1.9} /> : <KeyRound size={14} strokeWidth={1.9} />}</span>
                  <div className="min-w-0 flex-1">
                    <div className="flex items-center gap-2 text-[13px] text-fg">
                      <span className="truncate">{r.name}</span>
                      {r.kind === "main" && <Chip>main instance</Chip>}
                      {linked && <Chip tone="live">connected</Chip>}
                      {linked?.hasToken && <Chip>repo access</Chip>}
                    </div>
                    <div className="truncate text-2xs text-fg-subtle">
                      {linked ? (
                        <Tip content={`Linked ${fullDate(linked.createdAt)}`}>
                          <span>
                            {linked.login ? `@${linked.login} · ` : ""}
                            {linked.email} · last sign-in {ago(linked.lastLoginAt)}
                          </span>
                        </Tip>
                      ) : r.kind === "main" ? (
                        `Not connected. Continue with ${r.name} on the sign-in page connects it.`
                      ) : (
                        "Not connected"
                      )}
                    </div>
                  </div>
                  {linked ? (
                    <Button size="sm" variant="ghost" icon={Unlink} onClick={() => (r.kind === "main" ? disconnect(r.name) : unlinkIdentity(r.id, r.name))}>
                      {r.kind === "main" ? "Disconnect" : "Unlink"}
                    </Button>
                  ) : (
                    r.kind !== "main" && (
                      <Button size="sm" icon={Link2} disabled={!r.on} onClick={() => connect(r.id)}>
                        Connect
                      </Button>
                    )
                  )}
                </div>
              );
            }}
          </Rows>
        )}
      </div>
    </Section>
  );
}
