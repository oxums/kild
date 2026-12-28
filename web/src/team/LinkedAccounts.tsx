// Your linked sign-in accounts: every enabled provider, connected or not.
// Connect is a full page trip through the provider (link=true), unlink
// confirms (the server refuses when it's your only way in).
import { KeyRound, Layers, Link2, Unlink } from "lucide-react";
import { ago } from "@/lib/format";
import { mayLeave } from "@/peers/signin/again";
import { disconnect } from "@/peers/signin/ops";
import { fullDate } from "@/tokens/logic";
import { GitHubMark, ProblemCard, problemOf } from "@/tokens/parts";
import { Button } from "@/ui/button";
import { Tip } from "@/ui/tooltip";
import { ssoStartUrl } from "./logic";
import { unlinkIdentity } from "./ops";
import { card, Chip, Rows, Section, SkeletonRows } from "./parts";
import { useIdentities, useSsoOptions } from "./queries";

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
    <Section title="Linked accounts" icon={Link2} blurb="Identity providers you can sign in with. Connecting one also lets Kild act on GitHub as you in the repository picker.">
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
                <div className="flex min-h-[52px] items-center gap-3 px-4 py-2">
                  <span className="grid size-7 shrink-0 place-items-center rounded-md bg-surface-3 text-fg-muted">{r.kind === "github" ? <GitHubMark size={14} /> : r.kind === "main" ? <Layers size={14} strokeWidth={1.9} /> : <KeyRound size={14} strokeWidth={1.9} />}</span>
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
