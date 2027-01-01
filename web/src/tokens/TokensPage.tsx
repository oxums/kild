// /tokens — API tokens and OIDC federation (OXU-643).
//
// Top: your tokens as compact rows (type chip, name and hint, binding, scope
// chips, last use with the address in a tooltip, an expiry countdown that
// turns amber within ui.tokens.expiry_warn_days and red under a day), filtered
// Active / All / Federated and searchable. Bottom: a project's trust rules
// that let CI exchange OIDC tokens for short-lived Kild tokens.
// Layout follows Settings: inset cards of rows, every row with a context menu
// carrying the same actions as its buttons. Between them, Connect an AI agent
// is the way to that page (web/src/mcp).
import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { ArrowLeft, Bot, ChevronRight, FlaskConical, KeyRound, MoreHorizontal, Plus, RefreshCw, ShieldCheck, SquareTerminal, Workflow } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { projectsQuery, sessionQuery } from "@/api/queries";
import { setAppContext, useAppContext } from "@/app/context";
import { tokensRoute } from "@/app/router";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button, buttonVariants, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { CreateTokenDialog } from "./CreateDialog";
import { isCliToken } from "./device";
import { LinkedClis } from "./LinkedClis";
import { ago, bindingLabel, filterTokens, fullDate, ghFormOf, groupFederated, humanDuration, shortDuration, inactiveReason, tokenState, workflowYaml, type Directory, type TokenFilter } from "./logic";
import { tokenMenu, trustMenu, type TrustHandlers } from "./menus";
import { deleteTrust, revokeToken, toggleTrust } from "./ops";
import { Countdown, ProblemCard, problemOf, ProviderIcon, ScopeChips, ThroughMain, TypeChip, useNow } from "./parts";
import { useTokens, useTokensLive, useTrusts, useTrustsOf, useTokenOptions } from "./queries";
import { RotateDialog } from "./RotateDialog";
import { TestBox } from "./TestBox";
import { TrustWizard } from "./TrustWizard";
import type { CreatableType, Token, Trust } from "./types";

const LAST_PROJECT = "kild.tokens.project";

export function TokensPage() {
  const search = tokensRoute.useSearch();
  const navigate = useNavigate({ from: tokensRoute.fullPath });
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);
  useTokensLive();
  const dir = useQuery(projectsQuery).data;
  const pending = useTokens().isPending;
  const clearNew = () => void navigate({ search: (s) => ({ ...s, new: undefined, type: undefined }), replace: true });

  return (
    <div className="mx-auto h-full max-w-4xl overflow-y-auto px-2 pt-4 pb-24" style={{ scrollbarGutter: "stable" }}>
      <div className="mb-6 flex items-center gap-3">
        <IconButton label="Back to settings" icon={ArrowLeft} onClick={() => navigate({ to: "/settings" })} />
        <h1 className="font-display text-2xl font-semibold">API tokens</h1>
        <span className="flex-1" />
        <span className="text-xs text-fg-subtle">Every token expires. Kild stores only a hash of each secret.</span>
      </div>
      <TokensSection creating={search.new === "token"} createType={search.type} onCreated={clearNew} onNew={(type) => navigate({ search: (s) => ({ ...s, new: "token", type }) })} />
      {/* Shown once the list above has its height. */}
      <div className={cn(pending && "invisible")}>
        <Section title="Linked CLIs" icon={SquareTerminal} blurb="Terminals you signed in with kild link and approved in this browser. Each has its own token; revoke one to sign that machine out.">
          <LinkedClis card={card} dir={dir} />
        </Section>
        <Section
          title="Connect an AI agent"
          icon={Bot}
          blurb="Claude Code, Codex, Cursor and other agents work with Kild through its MCP server. Their page makes the token and the command that uses it."
          action={
            <Link to="/settings/mcp" className={buttonVariants({ size: "sm" })}>
              Connect an agent <ChevronRight size={14} />
            </Link>
          }
        />
        <TrustsSection adding={search.new === "trust"} onAdded={clearNew} projectFromUrl={search.project} />
      </div>
    </div>
  );
}

function Section({ title, icon: Icon, blurb, action, children }: { title: string; icon: typeof KeyRound; blurb?: ReactNode; action?: ReactNode; children?: ReactNode }) {
  return (
    <section className="mb-10">
      <header className="mb-2 flex items-center gap-2.5">
        <span className="grid size-6 place-items-center rounded-[7px] bg-surface-3 text-fg">
          <Icon size={13} strokeWidth={2} />
        </span>
        <h2 className="text-[15px] font-medium">{title}</h2>
        <span className="flex-1" />
        {action}
      </header>
      {blurb && <p className="mb-3 text-xs text-pretty text-fg-subtle">{blurb}</p>}
      {children}
    </section>
  );
}

const card = "overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]";
const tokenGrid = "grid grid-cols-[68px_minmax(0,1fr)_minmax(0,150px)_92px_92px_64px] items-center gap-3";

/** Stagger only the first reveal; rows added later just slide in. */
function useFirstReveal() {
  const first = useRef(true);
  useEffect(() => {
    const t = setTimeout(() => (first.current = false), 600);
    return () => clearTimeout(t);
  }, []);
  return first;
}

// ---------------------------------------------------------------- tokens

function TokensSection({ creating, createType, onCreated, onNew }: { creating: boolean; createType?: CreatableType; onCreated(): void; onNew(type?: CreatableType): void }) {
  const q = useTokens();
  useTokenOptions(); // warm the form's limits
  const dir = useQuery(projectsQuery).data;
  const showFed = useSetting("ui.tokens.show_federated");
  const [filter, setFilter] = useState<TokenFilter>("active");
  const [query, setQuery] = useState("");
  const [rotating, setRotating] = useState<Token | null>(null);
  const [rotateOpen, setRotateOpen] = useState(false);
  const [createSeq, setCreateSeq] = useState(0);
  const now = useNow();
  // Tokens from `kild link` live under Linked CLIs.
  const all = (q.data ?? []).filter((t) => !isCliToken(t));
  const list = filterTokens(all, filter, query, showFed, dir, now);
  const counts = {
    active: all.filter((t) => (showFed || t.type !== "fed") && tokenState(t, now) === "active").length,
    all: all.filter((t) => showFed || t.type !== "fed").length,
    federated: all.filter((t) => t.type === "fed").length,
  };
  const prevCreating = useRef(creating);
  useEffect(() => {
    if (creating && !prevCreating.current) setCreateSeq((n) => n + 1);
    prevCreating.current = creating;
  }, [creating]);

  const handlers = (t: Token) => ({
    rotate: () => {
      setRotating(t);
      setRotateOpen(true);
    },
    revoke: () => void revokeToken(t, dir),
  });

  return (
    <Section
      title="Your tokens"
      icon={KeyRound}
      blurb="For the CLI, scripts and CI. Personal tokens act as you everywhere; project and deploy tokens are bound to one place, so a leak stays small."
      action={
        <Button size="sm" variant="primary" icon={Plus} onClick={() => onNew()}>
          New token
        </Button>
      }
    >
      <div className="mb-2 flex items-center gap-2">
        <Segmented<TokenFilter>
          value={filter}
          onChange={setFilter}
          size="sm"
          aria-label="Filter tokens"
          items={[
            { value: "active", label: q.data ? `Active ${counts.active}` : "Active" },
            { value: "all", label: q.data ? `All ${counts.all}` : "All" },
            { value: "federated", label: q.data ? `Federated ${counts.federated}` : "Federated" },
          ]}
        />
        <span className="flex-1" />
        <SearchInput value={query} onChange={setQuery} placeholder="Search name, hint, scope…" aria-label="Search tokens" className="w-64" />
      </div>
      <div className={card}>
        <div className={cn(tokenGrid, "h-8 border-b border-line px-4 text-2xs text-fg-subtle")}>
          <span>Type</span>
          <span>Name</span>
          <span>Scopes</span>
          <span>Last used</span>
          <span>Expires</span>
          <span />
        </div>
        {q.isPending ? (
          <SkeletonRows />
        ) : q.isError ? (
          <div className="p-3">
            <ProblemCard problem={problemOf(q.error)} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />
          </div>
        ) : !all.length ? (
          <EmptyState
            icon={KeyRound}
            title="No API tokens yet"
            body="Create one for the CLI on your laptop, or a deploy token for CI. For GitHub Actions, a trust rule below needs no token at all."
            action={
              <Button variant="primary" size="sm" icon={Plus} onClick={() => onNew()}>
                Create a token
              </Button>
            }
          />
        ) : !list.length ? (
          <div className="flex h-24 flex-col items-center justify-center gap-1.5 text-xs text-fg-subtle">
            {query ? `No tokens match “${query}”.` : filter === "federated" ? "No federated tokens in the last 30 days. They appear here when CI uses a trust rule." : filter === "active" ? "No active tokens. Expired and revoked ones are under All for 30 days." : "Nothing here."}
            {query && (
              <Button size="xs" variant="ghost" onClick={() => setQuery("")}>
                Clear search
              </Button>
            )}
          </div>
        ) : filter === "federated" ? (
          <FederatedGroups list={list} dir={dir} now={now} handlers={handlers} />
        ) : (
          <Rows list={list} dir={dir} now={now} handlers={handlers} />
        )}
      </div>
      <CreateTokenDialog key={createSeq} open={creating} initialType={createType} onClose={onCreated} />
      {rotating && <RotateDialog key={rotating.id} token={rotating} open={rotateOpen} onClose={() => setRotateOpen(false)} />}
    </Section>
  );
}

function SkeletonRows() {
  return (
    <>
      {Array.from({ length: 3 }, (_, i) => (
        <div key={i} className={cn(tokenGrid, "min-h-[52px] px-4", i > 0 && "border-t border-line")}>
          <Skeleton className="h-[18px] w-[68px] rounded-full" />
          <span className="flex flex-col gap-1">
            <Skeleton className="h-4 w-40" />
            <Skeleton className="h-4 w-28" />
          </span>
          <Skeleton className="h-4 w-20 rounded-full" />
          <Skeleton className="h-4 w-14" />
          <Skeleton className="h-4 w-12" />
          <span />
        </div>
      ))}
    </>
  );
}

type Handlers = (t: Token) => { rotate(): void; revoke(): void };

function Rows({ list, dir, now, handlers, federated }: { list: Token[]; dir?: Directory; now: number; handlers: Handlers; federated?: boolean }) {
  const stagger = useSetting("ui.tokens.list_stagger");
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const first = useFirstReveal();
  return (
    <AnimatePresence initial={true}>
      {list.map((t, i) => (
        <motion.div
          key={t.id}
          layout="position"
          initial={{ opacity: 0, y: reduce ? 0 : 6 }}
          animate={{ opacity: 1, y: 0, transition: { ...spring, delay: first.current ? (i * stagger) / 1000 : 0 } }}
          exit={{ opacity: 0, transition: { duration: 0.12 } }}
          className={cn(i > 0 && "border-t border-line")}
        >
          <TokenRow t={t} dir={dir} now={now} h={handlers(t)} federated={federated} />
        </motion.div>
      ))}
    </AnimatePresence>
  );
}

function TokenRow({ t, dir, now, h, federated }: { t: Token; dir?: Directory; now: number; h: { rotate(): void; revoke(): void }; federated?: boolean }) {
  const menu = useContextMenu(() => tokenMenu(t, h));
  const state = tokenState(t, now);
  const reason = inactiveReason(t, now);
  const canRotate = state === "active" && t.type !== "fed" && t.type !== "oauth";
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button
    <div onContextMenu={menu} className={cn(tokenGrid, "group min-h-[52px] px-4 py-2 transition-[opacity,filter] duration-300", state !== "active" && "opacity-55 grayscale")}>
      <TypeChip type={t.type} />
      <div className="min-w-0">
        <div className="flex items-center gap-2 text-[13px] text-fg">
          <span className="truncate">{t.name}</span>
          <span className="shrink-0 font-mono text-2xs text-fg-subtle">{t.hint}</span>
          <ThroughMain device={t.device} />
        </div>
        <div className="truncate text-2xs text-fg-subtle" title={federated ? t.subject : undefined}>
          {federated && t.subject ? <span className="font-mono">{t.subject}</span> : bindingLabel(t, dir)}
        </div>
      </div>
      <ScopeChips scopes={t.scopes} max={2} />
      <span className="truncate text-xs text-fg-muted">
        {t.lastUsedAt ? (
          <Tip content={`${t.lastUsedIp ? `From ${t.lastUsedIp} · ` : ""}${fullDate(t.lastUsedAt)}`}>
            <span className="tabular">{ago(Date.parse(t.lastUsedAt), now)}</span>
          </Tip>
        ) : (
          <span className="text-fg-faint">Never</span>
        )}
      </span>
      <span className="truncate">
        {reason ? (
          <Tip content={fullDate(t.revokedAt ?? t.expiresAt)}>
            <span className={cn("text-xs", state === "revoked" ? "text-crashed/80" : "text-fg-subtle")}>{reason}</span>
          </Tip>
        ) : (
          <Countdown token={t} now={now} />
        )}
      </span>
      <span className="flex items-center justify-end gap-0.5">
        <span className={cn("transition-opacity duration-150", canRotate ? "opacity-0 group-hover:opacity-100 group-focus-within:opacity-100" : "invisible")}>
          <IconButton label="Rotate…" icon={RefreshCw} size="icon-sm" onClick={h.rotate} disabled={!canRotate} />
        </span>
        <IconButton label="More" icon={MoreHorizontal} size="icon-sm" onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, tokenMenu(t, h))} />
      </span>
    </div>
  );
}

function FederatedGroups({ list, dir, now, handlers }: { list: Token[]; dir?: Directory; now: number; handlers: Handlers }) {
  const groups = groupFederated(list);
  const pids = [...new Set(groups.map((g) => g.projectId).filter((x): x is string => !!x))];
  const trusts = useTrustsOf(pids);
  return (
    <>
      {groups.map((g, i) => {
        const tr = trusts.get(g.trustId);
        const project = dir?.projects.find((p) => p.id === (tr?.projectId ?? g.projectId));
        return (
          <div key={g.trustId} className={cn(i > 0 && "border-t border-line")}>
            <div className="flex h-8 items-center gap-2 bg-canvas/50 px-4 text-2xs text-fg-subtle">
              <Workflow size={12} aria-hidden />
              <span className="text-fg-muted">{tr?.name ?? (g.trustId ? `Trust rule ${g.trustId}` : "Unknown trust rule")}</span>
              {project && <span>· {project.name}</span>}
              <span className="ml-auto tabular">{g.tokens.length} recent</span>
            </div>
            <Rows list={g.tokens} dir={dir} now={now} handlers={handlers} federated />
          </div>
        );
      })}
    </>
  );
}

// ---------------------------------------------------------------- trust rules

function TrustsSection({ adding, onAdded, projectFromUrl }: { adding: boolean; onAdded(): void; projectFromUrl?: string }) {
  const dir = useQuery(projectsQuery).data;
  const ctx = useAppContext();
  const [picked, setPicked] = useState<string | null>(() => (typeof localStorage !== "undefined" ? localStorage.getItem(LAST_PROJECT) : null));
  const valid = (id: string | null | undefined) => (id && dir?.projects.some((p) => p.id === id) ? id : undefined);
  const projectId = valid(projectFromUrl) ?? valid(picked) ?? valid(ctx.projectId) ?? dir?.projects[0]?.id ?? "";
  const q = useTrusts(projectId || undefined);
  const me = useQuery(sessionQuery).data?.user;
  const limits = useTokenOptions().data?.limits;
  const install = useSetting("ui.tokens.ci_install");
  const now = useNow();
  const [wizard, setWizard] = useState<{ seq: number; edit?: Trust; bottom?: "workflow" | "test" } | null>(null);
  const [wizardOpen, setWizardOpen] = useState(false);
  const [testing, setTesting] = useState<Trust | null>(null);
  const [testOpen, setTestOpen] = useState(false);
  const seq = useRef(0);
  const stagger = useSetting("ui.tokens.list_stagger");
  const spring = useSpring("snappy");
  const first = useFirstReveal();

  const openWizard = (edit?: Trust, bottom?: "workflow" | "test") => {
    setWizard({ seq: ++seq.current, edit, bottom });
    setWizardOpen(true);
  };
  const prevAdding = useRef(false);
  useEffect(() => {
    if (adding && !prevAdding.current && projectId) openWizard();
    prevAdding.current = adding;
    // opens once per ?new=trust arrival; openWizard only sets state
    // oxlint-disable-next-line react/exhaustive-effect-dependencies
  }, [adding, projectId]);

  const pick = (id: string) => {
    setPicked(id);
    try {
      localStorage.setItem(LAST_PROJECT, id);
    } catch {
      // private mode: remembering is best-effort
    }
  };

  const handlers = (t: Trust) => ({
    copyWorkflow: () => void copy(workflowYaml({ url: location.origin, trustId: t.id, audience: t.audience, form: ghFormOf(t), install }), "workflow"),
    test: () => {
      setTesting(t);
      setTestOpen(true);
    },
    edit: () => openWizard(t),
    toggle: () => void toggleTrust(t, me?.id),
    remove: () => void deleteTrust(t),
  });

  return (
    <Section
      title="Federation"
      icon={ShieldCheck}
      blurb={
        <>
          Let GitHub Actions or any OIDC issuer deploy without a stored secret: CI shows Kild its signed OIDC token and gets a token that lives {limits ? humanDuration(limits.federatedTtlSeconds * 1000) : "minutes"}, acting as the rule's owner, bound to the rule's environment and scopes. Nothing to leak or rotate.
        </>
      }
      action={
        <div className="flex items-center gap-2">
          <Select value={projectId} onChange={pick} aria-label="Project" className="min-w-40" items={(dir?.projects ?? []).map((p) => ({ value: p.id, label: p.name }))} placeholder="No projects" />
          <Button size="sm" icon={Plus} onClick={() => openWizard()} disabled={!projectId}>
            Add trust rule
          </Button>
        </div>
      }
    >
      <div className={card}>
        {!dir ? (
          <div className="flex min-h-16 items-center gap-3 px-4">
            <Skeleton className="size-7 rounded-md" />
            <Skeleton className="h-4 flex-1" />
            <Skeleton className="h-4 w-20" />
          </div>
        ) : !projectId ? (
          <EmptyState icon={ShieldCheck} title="No projects yet" body="Trust rules belong to a project. Create one first." />
        ) : q.isPending ? (
          <div className="flex min-h-16 items-center gap-3 px-4">
            <Skeleton className="size-7 rounded-md" />
            <Skeleton className="h-4 flex-1" />
            <Skeleton className="h-4 w-20" />
          </div>
        ) : q.isError ? (
          <div className="p-3">
            <ProblemCard problem={problemOf(q.error)} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />
          </div>
        ) : !q.data.length ? (
          <EmptyState
            icon={Workflow}
            title="No trust rules in this project"
            body="Add one for a GitHub repository and paste the generated workflow. Every run gets its own short-lived token."
            action={
              <Button size="sm" variant="primary" icon={Plus} onClick={() => openWizard()}>
                Add trust rule
              </Button>
            }
          />
        ) : (
          <AnimatePresence initial={true}>
            {q.data.map((t, i) => (
              <motion.div
                key={t.id}
                layout="position"
                initial={{ opacity: 0, y: 6 }}
                animate={{ opacity: 1, y: 0, transition: { ...spring, delay: first.current ? (i * stagger) / 1000 : 0 } }}
                exit={{ opacity: 0, height: 0, transition: { duration: 0.18 } }}
                className={cn(i > 0 && "border-t border-line")}
              >
                <TrustRow t={t} dir={dir} now={now} h={handlers(t)} />
              </motion.div>
            ))}
          </AnimatePresence>
        )}
      </div>
      {wizard && projectId && (
        <TrustWizard
          key={wizard.seq}
          projectId={wizard.edit?.projectId ?? projectId}
          edit={wizard.edit}
          initialBottom={wizard.bottom}
          open={wizardOpen}
          onClose={() => {
            setWizardOpen(false);
            onAdded();
          }}
        />
      )}
      {testing && (
        <Dialog open={testOpen} onOpenChange={setTestOpen} title={`Test “${testing.name}”`} description="Paste a token from a CI run (or its claims) to see which conditions pass. Nothing is issued." size="md">
          <TestBox projectId={testing.projectId} target={() => ({ trustId: testing.id })} />
        </Dialog>
      )}
    </Section>
  );
}

function TrustRow({ t, dir, now, h }: { t: Trust; dir?: Directory; now: number; h: TrustHandlers }) {
  const menu = useContextMenu(() => trustMenu(t, h));
  const issuerHost = (() => {
    try {
      return new URL(t.issuer).host;
    } catch {
      return t.issuer;
    }
  })();
  const claims = Object.entries(t.claims ?? {});
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button
    <div onContextMenu={menu} className={cn("group flex min-h-16 items-center gap-3 px-4 py-2.5 transition-opacity duration-300", t.disabled && "opacity-60")}>
      <ProviderIcon provider={t.provider} />
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2 text-[13px] text-fg">
          <span className="truncate">{t.name}</span>
          <AnimatePresence initial={false}>
            {t.disabled && (
              <motion.span initial={{ opacity: 0, scale: 0.8 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.8 }} className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-[10px] leading-4 font-medium text-fg-muted">
                off
              </motion.span>
            )}
          </AnimatePresence>
        </div>
        <div className="flex min-w-0 items-center gap-1.5 text-2xs text-fg-subtle">
          <span className="shrink-0">{issuerHost}</span>
          <span className="truncate font-mono" title={t.subject}>
            sub {t.subject}
          </span>
        </div>
        <div className="mt-1 flex min-w-0 flex-wrap items-center gap-1">
          {claims.map(([k, v]) => (
            <span key={k} className="max-w-56 truncate rounded-full bg-tint/[0.06] px-1.5 font-mono text-[10px] leading-4 text-fg-muted" title={`${k} = ${v}`}>
              {k}={v}
            </span>
          ))}
          <span className="rounded-full bg-ram/14 px-1.5 text-[10px] leading-4 text-ram">{t.environmentId ? (dir?.environments.find((e) => e.id === t.environmentId)?.name ?? t.environmentId) : "whole project"}</span>
          <ScopeChips scopes={t.scopes} everything="all but manage" />
          <Tip content="Lifetime of each token CI gets">
            <span className="rounded-full bg-tint/[0.06] px-1.5 text-[10px] leading-4 whitespace-nowrap text-fg-subtle">{shortDuration(t.ttlSeconds * 1000)} tokens</span>
          </Tip>
        </div>
      </div>
      <div className="flex w-36 shrink-0 flex-col items-end text-right text-2xs">
        {t.lastUsedAt ? (
          <Tip content={`${t.lastSubject ?? ""}${t.lastIp ? ` · from ${t.lastIp}` : ""} · ${fullDate(t.lastUsedAt)}`}>
            <span className="text-fg-muted tabular">Used {ago(Date.parse(t.lastUsedAt), now)}</span>
          </Tip>
        ) : (
          <span className="text-fg-faint">Never used</span>
        )}
        <span className="text-fg-subtle tabular">
          {t.uses} {t.uses === 1 ? "token" : "tokens"} issued
        </span>
      </div>
      <Switch checked={!t.disabled} onCheckedChange={h.toggle} aria-label={t.disabled ? `Turn on ${t.name}` : `Turn off ${t.name}`} />
      <IconButton label="Test…" icon={FlaskConical} size="icon-sm" onClick={h.test} />
      <IconButton label="More" icon={MoreHorizontal} size="icon-sm" onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, trustMenu(t, h))} />
    </div>
  );
}
