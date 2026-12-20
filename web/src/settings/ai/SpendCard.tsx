// Settings → AI, under the choice cards: this month's AI spend in dollars (or
// tokens where nothing is priced) against the workspace limit, your own line,
// the split by provider and, for workspace admins, the people who used the most
// with their per-user limits. Instance admins set provider limits and prices.
//
// Research it follows:
// - Apple HIG "Gauges" (capacity style): a horizontal track filled to the value,
//   tinted warning then danger as it nears the limit (kept from the old meter).
// - OpenAI Platform "Limits" and Anthropic Console "Spend limits": a monthly
//   budget in dollars, an email threshold below it, requests refused past it.
//   Here the threshold is ai.spend.notify_percent and also tints the gauge.
// - Vercel "Spend Management" and GitHub "Budgets and alerts": per-product
//   budgets beside the account total, each with its own bar; the row menu edits it.
// - Datadog / Grafana Cloud usage pages: top consumers first, "show all" to expand
//   (NN/g progressive disclosure), a "custom" tag where an override beats the default.
// - OpenRouter / LiteLLM model price tables: $ per million tokens for input,
//   output, cache write and cache read, one row per model, custom ids allowed.
import { useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { Copy, KeyRound, MoreHorizontal, Pencil, Plus, RotateCw, Tag, Trash2, Undo2, UserPlus } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useRef, useState, type ReactNode } from "react";
import { projectsQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { useMembers } from "@/team/queries";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { Field, Input, SearchInput } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { parseScope } from "../links";
import { useSetting } from "../store";
import { formatHuman } from "../number-format";
import type { AiCardContext } from "./ProvidersCard";
import {
  addAmount,
  badField,
  currentOverrides,
  draftOf,
  fieldsOf,
  formatTokens,
  formatUsd,
  gaugeOf,
  hasLimit,
  limitText,
  NO_LIMIT,
  overridesOf,
  parseTokens,
  parseUsd,
  PRICE_FIELDS,
  priceOf,
  resetText,
  samePrice,
  spendApi,
  spendKeys,
  usdInput,
  type AILimit,
  type AISpend,
  type AISpendProvider,
  type AISpendUser,
  type Gauge,
  type PriceDraft,
  type PriceField,
  type Tone,
} from "./spend";


const TONE_BG: Record<Tone, string> = { accent: "bg-accent", warning: "bg-warning", danger: "bg-danger" };
const TONE_TEXT: Record<Tone, string> = { accent: "", warning: "text-warning", danger: "text-danger" };

type Dlg =
  | { kind: "limit"; title: string; description: string; initial: AILimit; save(l: AILimit): Promise<void> }
  | { kind: "prices"; provider: AISpendProvider }
  | { kind: "pick" };

/** The capacity gauge: a track and a fill that springs to the share used. */
function Bar({ g, className }: { g: Gauge; className?: string }) {
  const spring = useSpring("gentle");
  return (
    <div aria-hidden className={cn("overflow-hidden rounded-full bg-tint/[0.07]", className)}>
      <motion.div className={cn("h-full w-full origin-left rounded-full transition-colors duration-300", TONE_BG[g.tone])} initial={{ scaleX: 0 }} animate={{ scaleX: g.hasLimit ? g.bar : 0 }} transition={spring} />
    </div>
  );
}

/** "$1.20 of $5.00" or "$1.20 · no limit". */
const lineText = (g: Gauge) => (g.of === "no limit" ? `${g.used} · no limit` : `${g.used} ${g.of}`);

function updateSpend(qc: QueryClient, ws: string, f: (d: AISpend) => AISpend) {
  qc.setQueryData<AISpend>(spendKeys.spend(ws), (d) => d && f(d));
}

export function SpendCard({ scope, onScopeChange }: AiCardContext) {
  const at = parseScope(scope);
  const ws = at?.scope === "workspace" ? at.id : undefined;
  const qc = useQueryClient();
  const q = useQuery({ queryKey: spendKeys.spend(ws ?? ""), queryFn: () => spendApi.spend(ws!), enabled: !!ws, staleTime: 30_000, retry: false });
  const projects = useQuery({ ...projectsQuery, enabled: !ws });
  const [dlg, setDlg] = useState<Dlg | null>(null);
  const [open, setOpen] = useState(false);
  const [n, setN] = useState(0);
  const show = (d: Dlg) => {
    setDlg(d);
    setOpen(true);
    setN((x) => x + 1);
  };

  if (!ws) {
    const project = at?.scope === "project" ? projects.data?.projects.find((p) => p.id === at.id) : undefined;
    const target = project?.workspaceId ?? projects.data?.projects[0]?.workspaceId;
    return (
      <div className="mx-4 mb-3 flex items-center gap-3 rounded-md px-3 py-2 text-xs text-fg-subtle shadow-[0_0_0_1px_var(--color-line)]">
        <span className="flex-1 text-pretty">AI spend and its monthly limits are per workspace. Edit these settings for a workspace to see this month's spend and set its limits.</span>
        {target && (
          <Button size="xs" variant="ghost" onClick={() => onScopeChange(`workspace:${target}`)}>
            Edit for the workspace
          </Button>
        )}
      </div>
    );
  }

  if (q.isPending)
    return (
      <div className="mx-4 mb-3 rounded-md px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
        <div className="flex items-baseline gap-2">
          <Skeleton className="h-3.5 w-20" />
          <span className="flex-1" />
          <Skeleton className="h-3.5 w-32" />
        </div>
        <Skeleton className="mt-2 h-1.5 w-full" />
        <Skeleton className="mt-1.5 h-3 w-40" />
      </div>
    );
  if (q.error)
    return (
      <div className="mx-4 mb-3 flex items-center gap-3 rounded-md px-3 py-2 shadow-[0_0_0_1px_var(--color-line)]">
        <p className="flex-1 text-xs text-pretty text-fg-subtle">Couldn't load this month's AI spend. {errorText(q.error)}</p>
        <Button size="xs" icon={RotateCw} onClick={() => q.refetch()}>
          Retry
        </Button>
      </div>
    );

  const s = q.data;
  const refresh = () => qc.invalidateQueries({ queryKey: spendKeys.all });

  const saveUser = async (u: { userId: string; name: string }, l: AILimit) => {
    const r = await spendApi.setUserLimit(ws, u.userId, l);
    updateSpend(qc, ws, (d) => ({
      ...d,
      me: d.me.userId === r.userId ? r : d.me,
      users: d.users.some((x) => x.userId === r.userId) ? d.users.map((x) => (x.userId === r.userId ? r : x)) : [...d.users, r],
    }));
    toast({ title: `${u.name}'s monthly limit: ${limitText(l)}`, description: "It applies from their next request.", tone: "success" });
    void refresh();
  };
  const editUser = (u: { userId: string; name: string }, current?: AISpendUser) =>
    show({
      kind: "limit",
      title: `Monthly limit for ${u.name}`,
      description: "Overrides the workspace's per-user default (ai.spend.user_monthly_usd and ai.spend.user_monthly_tokens) for this person, in this workspace only.",
      initial: current?.override ?? current?.limit ?? NO_LIMIT,
      save: (l) => saveUser(u, l),
    });
  const removeOverride = async (u: AISpendUser) => {
    const ok = await confirm({
      title: `Remove ${u.name}'s custom limit?`,
      body: "They get the workspace's per-user default again (ai.spend.user_monthly_usd and ai.spend.user_monthly_tokens).",
      confirmLabel: "Remove override",
      danger: true,
    });
    if (!ok) return;
    updateSpend(qc, ws, (d) => ({ ...d, users: d.users.map((x) => (x.userId === u.userId ? { ...x, override: undefined } : x)) }));
    try {
      await spendApi.removeUserLimit(ws, u.userId);
      toast({ title: `${u.name} is back on the default limit`, tone: "success" });
    } catch (e) {
      toast({ title: `Couldn't remove ${u.name}'s custom limit`, description: errorText(e), tone: "danger" });
    }
    await refresh();
  };

  const saveProvider = async (p: AISpendProvider, l: AILimit) => {
    // The PUT carries the whole override map: keep the prices as they are.
    const b = await qc.fetchQuery({ queryKey: spendKeys.budget(p.id), queryFn: () => spendApi.budget(p.id), staleTime: 0 });
    const r = await spendApi.setBudget(p.id, { limit: l, prices: currentOverrides(b.prices) });
    qc.setQueryData(spendKeys.budget(p.id), r);
    updateSpend(qc, ws, (d) => ({ ...d, providers: d.providers.map((x) => (x.id === p.id ? { ...x, limit: r.limit } : x)) }));
    void refresh();
  };
  const editProvider = (p: AISpendProvider) =>
    show({
      kind: "limit",
      title: `Monthly limit for ${p.name}`,
      description: `Counts every workspace's use of ${p.name}'s shared key this month. Requests on people's own keys don't count.`,
      initial: p.limit,
      save: async (l) => {
        await saveProvider(p, l);
        toast({ title: `${p.name}'s monthly limit: ${limitText(l)}`, tone: "success" });
      },
    });
  const removeProviderLimit = async (p: AISpendProvider) => {
    const ok = await confirm({ title: `Remove ${p.name}'s monthly limit?`, body: "Requests to it are no longer stopped by a provider limit. Workspace and per-user limits still apply.", confirmLabel: "Remove limit", danger: true });
    if (!ok) return;
    try {
      await saveProvider(p, NO_LIMIT);
      toast({ title: `${p.name} has no monthly limit now`, tone: "success" });
    } catch (e) {
      toast({ title: `Couldn't remove ${p.name}'s limit`, description: errorText(e), tone: "danger" });
    }
  };

  return (
    <>
      <WorkspaceGauge s={s} />
      {s.providers.length > 0 && <Providers s={s} onEdit={editProvider} onPrices={(p) => show({ kind: "prices", provider: p })} onRemove={removeProviderLimit} />}
      {s.canManageWorkspace && <People s={s} onEdit={(u) => editUser(u, u)} onRemove={removeOverride} onAdd={() => show({ kind: "pick" })} />}
      {dlg?.kind === "limit" && <LimitDialog key={n} open={open} onOpenChange={setOpen} {...dlg} />}
      {dlg?.kind === "prices" && <PricesDialog key={n} open={open} onOpenChange={setOpen} provider={dlg.provider} ws={ws} />}
      {dlg?.kind === "pick" && (
        <PickUserDialog
          key={n}
          open={open}
          onOpenChange={setOpen}
          ws={ws}
          users={s.users}
          onPick={(m) =>
            editUser(
              m,
              s.users.find((u) => u.userId === m.userId),
            )
          }
        />
      )}
    </>
  );
}

function WorkspaceGauge({ s }: { s: AISpend }) {
  const g = gaugeOf(s.workspace, s.notifyPercent);
  const meUsed = s.ownKeyCounts ? addAmount(s.me.used, s.me.own) : s.me.used;
  const me = gaugeOf({ used: meUsed, limit: s.me.limit }, s.notifyPercent);
  const u = s.workspace.used;
  const l = s.workspace.limit;
  const detail = [
    `Tokens: ${formatHuman(u.tokens, "tokens")}${l.tokens ? ` of ${formatHuman(l.tokens, "tokens")}` : " (no token limit)"}`,
    `Dollars: ${formatUsd(u.costMicros)}${l.usdMicros ? ` of ${formatUsd(l.usdMicros)}` : " (no dollar limit)"}`,
    "Input and output tokens count; cache reads don't.",
  ].join(" · ");
  const unpriced = g.usd && u.unpricedTokens > 0;
  return (
    <div className="mx-4 mb-3 rounded-md px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-baseline gap-2 text-xs">
        <span className="font-medium text-fg-muted">This month</span>
        <span className="flex-1" />
        <Tip content={detail}>
          <span className="text-fg tabular">
            {g.used}
            <span className="text-fg-subtle"> {g.of}</span>
          </span>
        </Tip>
      </div>
      <meter className="sr-only" aria-label={g.usd ? "Dollars spent this month" : "Tokens used this month"} min={0} max={1} low={s.notifyPercent ? s.notifyPercent / 100 : undefined} high={0.999} value={g.bar} />
      <Bar g={g} className="mt-2 h-1.5" />
      <div className="mt-1.5 flex items-start gap-3 text-2xs text-fg-subtle">
        <p className="min-w-0 flex-1 text-pretty">
          {resetText(s.resetsAt)}.
          {g.frac >= 1 && <span className="text-danger"> The workspace limit is reached: the assistant stops until then, or raise ai.spend.monthly_usd or ai.spend.monthly_tokens below.</span>}
          {unpriced && (
            <Tip content={`${u.unpricedTokens.toLocaleString()} tokens on models with no price count as tokens only; set prices per provider.`}>
              <span className="ml-1 text-fg-faint underline decoration-fg-faint decoration-dotted underline-offset-2">+{formatTokens(u.unpricedTokens)} unpriced</span>
            </Tip>
          )}
        </p>
        <Tip content={me.frac >= 1 ? "You reached your limit: a workspace admin can raise it here (your override) or with ai.spend.user_monthly_usd." : s.ownKeyCounts ? "Your use, own keys included" : "Your use on the workspace's keys"}>
          <span className={cn("shrink-0 tabular", TONE_TEXT[me.tone])}>You: {lineText(me)}</span>
        </Tip>
      </div>
    </div>
  );
}

function SectionHead({ title, count, tip, children }: { title: string; count?: number; tip?: string; children?: ReactNode }) {
  return (
    <div className="flex h-7 items-center gap-2 px-4">
      <Tip content={tip}>
        <h3 className="text-xs font-medium text-fg-muted">{title}</h3>
      </Tip>
      {count != null && <span className="text-2xs text-fg-faint tabular">{count}</span>}
      <span className="flex-1" />
      {children}
    </div>
  );
}

function Providers({ s, onEdit, onPrices, onRemove }: { s: AISpend; onEdit(p: AISpendProvider): void; onPrices(p: AISpendProvider): void; onRemove(p: AISpendProvider): void }) {
  return (
    <div className="mb-2">
      <SectionHead title="By provider" tip="Instance-wide this month, on each provider's shared key. A provider limit counts every workspace." />
      <ul className="flex flex-col px-2">
        {s.providers.map((p) => (
          <ProviderSpendRow key={p.id} p={p} s={s} onEdit={onEdit} onPrices={onPrices} onRemove={onRemove} />
        ))}
      </ul>
    </div>
  );
}

function ProviderSpendRow({ p, s, onEdit, onPrices, onRemove }: { p: AISpendProvider; s: AISpend; onEdit(p: AISpendProvider): void; onPrices(p: AISpendProvider): void; onRemove(p: AISpendProvider): void }) {
  const g = gaugeOf(p, s.notifyPercent, p.priced);
  const entries = (): MenuEntry[] => [
    { kind: "item", label: "Set monthly limit…", icon: Pencil, onSelect: () => onEdit(p) },
    { kind: "item", label: "Prices…", icon: Tag, onSelect: () => onPrices(p) },
    { kind: "separator" },
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void copy(p.id, "id") },
    { kind: "separator" },
    { kind: "item", label: "Remove limit…", icon: Trash2, danger: true, disabled: hasLimit(p.limit) ? false : "It has no limit", onSelect: () => onRemove(p) },
  ];
  const menu = useContextMenu(entries);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; every action is also behind the ⋯ button
    <li onContextMenu={s.canManageProviders ? menu : undefined} className="flex h-8 items-center gap-3 rounded-md px-2 transition-colors duration-150 hover:bg-tint/[0.03]">
      <span className="min-w-0 flex-1 truncate text-xs text-fg">{p.name}</span>
      {!p.priced && (
        <Tip content={`No model of ${p.name} has a price, so it counts tokens only.${s.canManageProviders ? " Set prices with Prices…." : ""}`}>
          <span className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-2xs leading-4 text-fg-muted">tokens only</span>
        </Tip>
      )}
      <Tip content={g.hasLimit ? `${Math.round(g.frac * 100)}% of its monthly limit (${limitText(p.limit)})` : "No monthly limit"}>
        <span className={cn("w-36 shrink-0 text-right text-2xs text-fg-subtle tabular", TONE_TEXT[g.tone])}>
          <span className="text-fg">{g.used}</span> {g.of}
        </span>
      </Tip>
      {/* The track's width is kept without a limit, so rows line up. */}
      <span className="w-16 shrink-0">{g.hasLimit && <Bar g={g} className="h-1" />}</span>
      {s.canManageProviders && <DropdownMenu align="end" entries={entries()} trigger={<IconButton label={`More for ${p.name}`} icon={MoreHorizontal} size="icon-sm" />} />}
    </li>
  );
}

function People({ s, onEdit, onRemove, onAdd }: { s: AISpend; onEdit(u: AISpendUser): void; onRemove(u: AISpendUser): void; onAdd(): void }) {
  const [all, setAll] = useState(false);
  const spring = useSpring("bouncy");
  const top = useSetting("ui.ai.spend_top_users");
  const shown = all ? s.users : s.users.slice(0, top);
  return (
    <div className="mb-3">
      <SectionHead title="People" count={s.users.length} tip="Everyone who used the AI in this workspace this month or has a custom limit, most spent first.">
        <Button size="xs" variant="ghost" icon={UserPlus} onClick={onAdd} className="-mr-1.5">
          Add override
        </Button>
      </SectionHead>
      {s.users.length === 0 ? (
        <p className="mx-4 text-2xs text-fg-subtle">Nobody used the AI in this workspace yet this month.</p>
      ) : (
        <ul className="flex flex-col px-2">
          <AnimatePresence initial={false}>
            {shown.map((u) => (
              <motion.li key={u.userId} initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
                <PersonRow u={u} s={s} onEdit={onEdit} onRemove={onRemove} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}
      {s.users.length > top && (
        <Button size="xs" variant="ghost" onClick={() => setAll((a) => !a)} className="mt-0.5 ml-2.5">
          {all ? "Show fewer" : `Show all ${s.users.length}`}
        </Button>
      )}
    </div>
  );
}

function PersonRow({ u, s, onEdit, onRemove }: { u: AISpendUser; s: AISpend; onEdit(u: AISpendUser): void; onRemove(u: AISpendUser): void }) {
  const used = s.ownKeyCounts ? addAmount(u.used, u.own) : u.used;
  const g = gaugeOf({ used, limit: u.limit }, s.notifyPercent);
  const own = u.own.tokens > 0 || u.own.costMicros > 0;
  const entries = (): MenuEntry[] => [
    { kind: "item", label: "Edit limit…", icon: Pencil, onSelect: () => onEdit(u) },
    ...(u.email ? [{ kind: "item" as const, label: "Copy email", icon: Copy, onSelect: () => void copy(u.email!, "email") }] : []),
    { kind: "separator" },
    { kind: "item", label: "Remove override…", icon: Undo2, danger: true, disabled: u.override ? false : "They're on the default limit", onSelect: () => onRemove(u) },
  ];
  const menu = useContextMenu(entries);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every action is also behind the ⋯ button
    <div onContextMenu={menu} className="flex h-8 items-center gap-3 rounded-md px-2 transition-colors duration-150 hover:bg-tint/[0.03]">
      <Tip content={u.email}>
        <span className="min-w-0 flex-1 truncate text-xs text-fg">
          {u.name}
          {u.userId === s.me.userId && <span className="text-fg-faint"> (you)</span>}
        </span>
      </Tip>
      {own && (
        <Tip content={s.ownKeyCounts ? "On their own keys: counts against their limit (ai.spend.own_key_counts)" : "On their own keys: no limit counts it (ai.spend.own_key_counts is off)"}>
          <span className="inline-flex shrink-0 items-center gap-0.5 text-2xs text-fg-faint tabular">
            <KeyRound size={9} aria-hidden />+{g.usd ? formatUsd(u.own.costMicros) : formatTokens(u.own.tokens)}
          </span>
        </Tip>
      )}
      <Tip content={g.hasLimit ? `${Math.round(g.frac * 100)}% of ${limitText(u.limit)}${u.override ? " (custom)" : " (workspace default)"}` : "No limit"}>
        <span className={cn("w-36 shrink-0 text-right text-2xs text-fg-subtle tabular", TONE_TEXT[g.tone])}>
          <span className="text-fg">{g.used}</span> {g.of}
        </span>
      </Tip>
      <span className="flex w-16 shrink-0 items-center gap-1">
        {g.hasLimit && <Bar g={g} className="h-1 flex-1" />}
        {u.override && <span className="rounded-full bg-accent/12 px-1 text-[10px] leading-3.5 text-accent">custom</span>}
      </span>
      <DropdownMenu align="end" entries={entries()} trigger={<IconButton label={`More for ${u.name}`} icon={MoreHorizontal} size="icon-sm" />} />
    </div>
  );
}

function LimitDialog({ open, onOpenChange, title, description, initial, save }: { open: boolean; onOpenChange(o: boolean): void } & Omit<Extract<Dlg, { kind: "limit" }>, "kind">) {
  const tokId = useId();
  const usdId = useId();
  const spring = useSpring("bouncy");
  const [tokens, setTokens] = useState(initial.tokens ? String(initial.tokens) : "");
  const [usd, setUsd] = useState(usdInput(initial.usdMicros));
  const [error, setError] = useState<string | null>(null);
  const t = parseTokens(tokens);
  const d = parseUsd(usd);
  const ok = t !== undefined && d !== undefined;
  const submit = async () => {
    if (!ok) return;
    try {
      await save({ tokens: t, usdMicros: d });
      onOpenChange(false);
    } catch (e) {
      setError(errorText(e));
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      size="sm"
      title={title}
      description={description}
      footer={
        <>
          <Button variant="ghost" size="sm" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button variant="primary" size="sm" disabled={!ok} onClick={submit}>
            Save
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <p className="text-xs text-pretty text-fg-subtle">Set either or both; leave one empty for no limit. Whichever is reached first stops requests until the month resets.</p>
        <div className="grid grid-cols-2 gap-3">
          <Field label="Dollars per month" htmlFor={usdId} hint="Like 5 or 12.50" error={d === undefined && "Type a dollar amount, like 5 or 12.50"}>
            <div className="relative">
              <span aria-hidden className="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2 text-xs text-fg-subtle">
                $
              </span>
              {/* oxlint-disable-next-line jsx-a11y/no-autofocus -- the dialog opens to type this */}
              <Input id={usdId} autoFocus inputMode="decimal" placeholder="No limit" value={usd} onChange={(e) => {
                  setUsd(e.target.value);
                  setError(null);
                }} className="h-8 w-full pl-5 text-[13px] tabular" />
            </div>
          </Field>
          <Field label="Tokens per month" htmlFor={tokId} hint="Like 500k or 2M" error={t === undefined && "Type a number of tokens, like 500k or 2M"}>
            <Input id={tokId} placeholder="No limit" value={tokens} onChange={(e) => {
                setTokens(e.target.value);
                setError(null);
              }} className="h-8 w-full text-[13px] tabular" />
          </Field>
        </div>
        <button type="submit" tabIndex={-1} aria-hidden className="sr-only" />
      </form>
      <AnimatePresence initial={false}>
        {error && (
          <motion.p key="err" role="alert" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <span className="mt-2 block rounded-sm bg-danger/10 px-2.5 py-1.5 text-xs text-pretty text-fg">{error}</span>
          </motion.p>
        )}
      </AnimatePresence>
    </Dialog>
  );
}

function PickUserDialog({ open, onOpenChange, ws, users, onPick }: { open: boolean; onOpenChange(o: boolean): void; ws: string; users: AISpendUser[]; onPick(m: { userId: string; name: string }): void }) {
  const q = useMembers("workspace", ws);
  const [text, setText] = useState("");
  const needle = text.trim().toLowerCase();
  const list = (q.data ?? []).filter((m) => !m.disabled && (!needle || m.name.toLowerCase().includes(needle) || m.email.toLowerCase().includes(needle)));
  const custom = new Set(users.filter((u) => u.override).map((u) => u.userId));
  return (
    <Dialog open={open} onOpenChange={onOpenChange} size="sm" title="Add a limit override" description="Pick who gets a monthly limit of their own instead of the workspace's per-user default.">
      {/* oxlint-disable-next-line jsx-a11y/no-autofocus -- the dialog opens to search */}
      <SearchInput autoFocus value={text} onChange={setText} placeholder="Search people" aria-label="Search people" />
      <div className="mt-2 flex h-60 flex-col overflow-y-auto">
        {q.isPending ? (
          [0, 1, 2].map((i) => <Skeleton key={i} className="my-1 h-7 w-full" />)
        ) : q.error ? (
          <div className="flex items-center gap-2 py-2 text-xs text-fg-subtle">
            <span className="flex-1 text-pretty">Couldn't load the workspace's members. {errorText(q.error)}</span>
            <Button size="xs" icon={RotateCw} onClick={() => q.refetch()}>
              Retry
            </Button>
          </div>
        ) : list.length === 0 ? (
          <p className="py-2 text-xs text-fg-subtle">{needle ? `Nobody matches “${text.trim()}”.` : "This workspace has no members yet: invite people in Settings → Team."}</p>
        ) : (
          list.map((m) => (
            <button
              key={m.userId}
              type="button"
              onClick={() => onPick(m)}
              className="flex h-9 shrink-0 items-center gap-2 rounded-sm px-2 text-left transition-[background-color,scale] duration-150 hover:bg-tint/[0.05] active:scale-[0.98] k-ring"
            >
              <span className="min-w-0 flex-1 truncate text-xs text-fg">{m.name}</span>
              <span className="min-w-0 truncate text-2xs text-fg-subtle">{m.email}</span>
              {custom.has(m.userId) && <span className="rounded-full bg-accent/12 px-1 text-[10px] leading-3.5 text-accent">custom</span>}
            </button>
          ))
        )}
      </div>
    </Dialog>
  );
}

const FIELD_LABEL: Record<PriceField, string> = { input: "Input", output: "Output", cacheWrite: "Cache write", cacheRead: "Cache read" };
const COLS = "grid grid-cols-[minmax(0,1fr)_repeat(4,4.25rem)_5.25rem_1.75rem] items-center gap-1.5";

function PricesDialog({ open, onOpenChange, provider, ws }: { open: boolean; onOpenChange(o: boolean): void; provider: AISpendProvider; ws: string }) {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: spendKeys.budget(provider.id), queryFn: () => spendApi.budget(provider.id), staleTime: 0, retry: false });
  const [drafts, setDrafts] = useState<PriceDraft[] | null>(null);
  if (q.data && drafts === null) setDrafts(q.data.prices.map(draftOf));
  const [model, setModel] = useState("");
  const [addError, setAddError] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const table = useRef<HTMLDivElement>(null);
  const spring = useSpring("bouncy");
  const rows = drafts ?? [];
  const invalid = rows.some((d) => badField(d));
  const overrides = overridesOf(rows);
  const count = Object.keys(overrides).length;

  const patch = (m: string, f: (d: PriceDraft) => PriceDraft) => {
    setError(null);
    setDrafts((ds) => ds && ds.map((d) => (d.model === m ? f(d) : d)));
  };
  const add = () => {
    const id = model.trim();
    if (!id) return;
    if (rows.some((d) => d.model === id)) return setAddError(`${id} is already in the list`);
    setDrafts((ds) => [...(ds ?? []), { model: id, source: "none", fields: fieldsOf(undefined) }]);
    setModel("");
    requestAnimationFrame(() => table.current?.querySelector<HTMLInputElement>(`[data-model="${CSS.escape(id)}"] input`)?.focus());
  };
  const save = async () => {
    if (!q.data) return;
    try {
      const r = await spendApi.setBudget(provider.id, { limit: q.data.limit, prices: overrides });
      qc.setQueryData(spendKeys.budget(provider.id), r);
      await qc.invalidateQueries({ queryKey: spendKeys.spend(ws) });
      toast({ title: `${provider.name}'s prices are saved`, description: "Usage from now on is costed with them; this month's earlier requests keep their cost.", tone: "success" });
      onOpenChange(false);
    } catch (e) {
      setError(errorText(e));
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      size="lg"
      title={`Prices for ${provider.name}`}
      description="Dollars per million tokens. Prices come from models.dev (ai.prices.url) or a built-in list; an edit here overrides them for this provider. A model with no price counts tokens only."
      footer={
        <>
          <span className="mr-auto text-2xs text-fg-subtle tabular">{count === 0 ? "No overrides" : `${count} ${count === 1 ? "override" : "overrides"}`}</span>
          <Button variant="ghost" size="sm" onClick={() => onOpenChange(false)}>
            Cancel
          </Button>
          <Button variant="primary" size="sm" disabled={!drafts || invalid} onClick={save}>
            Save prices
          </Button>
        </>
      }
    >
      {q.isPending ? (
        <div className="flex flex-col gap-1.5">
          {[0, 1, 2].map((i) => (
            <Skeleton key={i} className="h-7 w-full" />
          ))}
        </div>
      ) : q.error ? (
        <div className="flex items-center gap-2 text-xs text-fg-subtle">
          <span className="flex-1 text-pretty">Couldn't load {provider.name}'s prices. {errorText(q.error)}</span>
          <Button size="xs" icon={RotateCw} onClick={() => q.refetch()}>
            Retry
          </Button>
        </div>
      ) : (
        <div ref={table} className="flex flex-col">
          <div className={cn(COLS, "pb-1 text-2xs text-fg-subtle")}>
            <span>Model</span>
            {PRICE_FIELDS.map((f) => (
              <span key={f} className="text-right">
                {FIELD_LABEL[f]}
              </span>
            ))}
            <span className="pl-1">Source</span>
            <span />
          </div>
          <AnimatePresence initial={false}>
            {rows.map((d) => (
              <motion.div key={d.model} initial={{ opacity: 0, y: -4 }} animate={{ opacity: 1, y: 0 }} transition={spring}>
                <PriceRow d={d} onChange={(f) => patch(d.model, f)} />
              </motion.div>
            ))}
          </AnimatePresence>
          <form
            className={cn(COLS, "mt-1.5")}
            onSubmit={(e) => {
              e.preventDefault();
              add();
            }}
          >
            <Input
              mono
              aria-label="Custom model id"
              placeholder="Custom model id, like llama3.1:8b"
              value={model}
              onChange={(e) => {
                setModel(e.target.value);
                setAddError(null);
              }}
              aria-invalid={!!addError}
              className="col-span-5 h-7 text-xs"
            />
            <Button type="submit" size="xs" icon={Plus} disabled={!model.trim()} className="col-span-2">
              Add model
            </Button>
          </form>
          <p className={cn("mt-1 min-h-4 text-2xs leading-4 text-danger transition-opacity duration-150", !addError && "opacity-0")} role={addError ? "alert" : undefined}>
            {addError}
          </p>
          <AnimatePresence initial={false}>
            {error && (
              <motion.p key="err" role="alert" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
                <span className="block rounded-sm bg-danger/10 px-2.5 py-1.5 text-xs text-pretty text-fg">{error}</span>
              </motion.p>
            )}
          </AnimatePresence>
        </div>
      )}
    </Dialog>
  );
}

function PriceRow({ d, onChange }: { d: PriceDraft; onChange(f: (d: PriceDraft) => PriceDraft): void }) {
  const p = priceOf(d);
  const bad = badField(d);
  const atDefault = !bad && samePrice(p, d.default);
  const chip = bad ? null : !p ? "tokens only" : !samePrice(p, d.default) ? "override" : d.source === "override" ? "default" : d.source;
  const reset = () => onChange((x) => ({ ...x, fields: fieldsOf(x.default) }));
  const resetLabel = d.default ? "Reset to default" : "Clear price";
  const menu = useContextMenu((): MenuEntry[] => [
    { kind: "item", label: resetLabel, icon: Undo2, disabled: atDefault ? "Already the default" : false, onSelect: reset },
    { kind: "item", label: "Copy model id", icon: Copy, onSelect: () => void copy(d.model, "model id") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; reset is also a button on the row
    <div data-model={d.model} onContextMenu={menu} className={cn(COLS, "group/r -mx-1.5 rounded-sm px-1.5 py-0.5 transition-colors duration-150 hover:bg-tint/[0.03]")}>
      <Tip content={d.name && d.name !== d.model ? d.name : undefined}>
        <span className="truncate font-mono text-xs text-fg">{d.model}</span>
      </Tip>
      {PRICE_FIELDS.map((f) => (
        <Input
          key={f}
          aria-label={`${FIELD_LABEL[f]} price of ${d.model}, dollars per million tokens`}
          inputMode="decimal"
          placeholder={d.default ? usdInput(d.default[f]) || "0" : "–"}
          value={d.fields[f]}
          aria-invalid={bad === f}
          onChange={(e) => {
            const v = e.target.value;
            onChange((x) => ({ ...x, fields: { ...x.fields, [f]: v } }));
          }}
          className={cn("h-7 w-full px-1.5 text-right text-xs tabular", bad === f && "shadow-[0_0_0_1px_var(--color-danger)]")}
        />
      ))}
      <span className="pl-1">
        {chip && (
          <span className={cn("inline-block rounded-full px-1.5 text-2xs leading-4", chip === "override" ? "bg-accent/12 text-accent" : "bg-tint/[0.07] text-fg-muted")}>{chip}</span>
        )}
      </span>
      <Tip content={atDefault ? "Already the default" : resetLabel}>
        <Button
          size="icon-sm"
          variant="ghost"
          aria-label={`${resetLabel} for ${d.model}`}
          disabled={atDefault}
          onClick={reset}
          className="opacity-0 transition-opacity duration-150 group-hover/r:opacity-100 group-focus-within/r:opacity-100 focus-visible:opacity-100"
        >
          <Undo2 size={13} />
        </Button>
      </Tip>
    </div>
  );
}
