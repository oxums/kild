// Settings → AI, above the rows: every AI provider (an ai/* component instance)
// as a compact card, what the assistant and coding tasks ask at this scope, and
// this month's tokens against the workspace's limit.
//
// Research it follows:
// - Zed's LLM Providers settings (zed.dev/docs/ai/use-api-access): one block per
//   provider with its own key and API URL, several side by side, the default model
//   picked separately. Kild goes further: several of one type, each a component.
// - Apple HIG "Gauges" (capacity style): a horizontal track filled to the value,
//   the usage meter here; its colour turns warning/danger near the limit.
// - NN/g progressive disclosure: one scannable row per provider; the problem line
//   (what, why, fix) only appears when something is wrong.
// Health: each provider is tested in turn (staggered: the next starts when the
// previous settles), then again every ui.ai.health_interval while the tab is visible.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import {
  Activity,
  Bot,
  Check,
  Code2,
  Copy,
  CopyPlus,
  KeyRound,
  MoreHorizontal,
  Pencil,
  Plus,
  Power,
  RotateCw,
  Settings2,
  Smile,
  Sparkles,
  Star,
  Tag,
  Trash2,
  Undo2,
  X,
} from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState } from "react";
import { projectsQuery } from "@/api/queries";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerFill } from "@/ui/spinners";
import { SwapLabel } from "@/ui/swap-label";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { parseScope } from "../links";
import { getSetting, useSetting } from "../store";
import { formatHuman } from "../number-format";
import { aiApi, aiKeys, type AIPriceStatus, type AIProvider, type AIProviders } from "./api";
import { deleteProvider, pickProviderHere, refreshAi, removeOwnKey, setDefaultProvider, setProviderEnabled } from "./actions";
import type { Icon } from "@/api/types";
import { InstanceLogoPicker } from "@/components/InstanceLogo";
import { setComponentIcon } from "@/screens/component-state";
import { AddProviderDialog } from "./AddProviderDialog";
import { ChoiceCards } from "./ChoiceCards";
import { onAddRequest, takeAddRequest } from "./add-request";
import { AiDialogHost, openAiDialog } from "./dialogs";
import { chainOf, putProvider, useAiProviders, useHealth, useNumberSetting } from "./hooks";
import { hostOf, pricesLine, sortProviders } from "./logic";

export interface AiCardContext {
  scope?: string;
  onScopeChange(scope: string | undefined): void;
  /** ai.* settings a search or #key link points at (the choice cards mark them). */
  focus?: ReadonlySet<string>;
}


/** True once `on` has stayed true for ms (spinners only for slow requests). */
function useDelayed(on: boolean, ms: number) {
  const [late, setLate] = useState(false);
  useEffect(() => {
    if (!on) return;
    const t = setTimeout(() => setLate(true), ms);
    return () => {
      clearTimeout(t);
      setLate(false);
    };
  }, [on, ms]);
  return on && late;
}

export function AiProvidersCard({ scope, onScopeChange, focus }: AiCardContext) {
  const q = useAiProviders(scope);
  // "Add provider" from the assistant opens the dialog (add-request.ts).
  const [adding, setAdding] = useState(takeAddRequest);
  useEffect(() => onAddRequest(() => setAdding(true)), []);
  const [settled, setSettled] = useState<ReadonlySet<string>>(() => new Set());
  const spring = useSpring("bouncy");
  const qc = useQueryClient();
  if (q.isPending)
    return (
      <div className="flex flex-col gap-2 px-4 py-3">
        <Skeleton className="h-11 w-full" />
        <Skeleton className="h-11 w-full" />
      </div>
    );
  if (q.error)
    return (
      <div className="flex items-center gap-3 px-4 py-3">
        <p className="flex-1 text-xs text-pretty text-fg-subtle">Couldn't load the AI providers. {errorText(q.error)}</p>
        <Button size="xs" icon={RotateCw} onClick={() => q.refetch()}>
          Retry
        </Button>
      </div>
    );
  const data = q.data;
  const list = sortProviders(data.items);
  const names = list.map((p) => p.name);
  const markSettled = (id: string) => setSettled((s) => (s.has(id) ? s : new Set(s).add(id)));
  return (
    <div className="flex flex-col">
      <div className="flex items-center gap-2 px-4 pt-3 pb-1.5">
        <h3 className="text-xs font-medium text-fg-muted">Providers</h3>
        <span className="text-2xs text-fg-faint tabular">{list.length}</span>
        <span className="flex-1" />
        {list.some((p) => p.enabled) && (
          <Tip content="Ask every provider that is on now">
            <Button
              size="xs"
              variant="ghost"
              icon={Activity}
              onClick={() =>
                Promise.all(list.filter((p) => p.enabled).map((p) => qc.fetchQuery({ queryKey: aiKeys.health(p.id), queryFn: () => aiApi.test(p.id), staleTime: 0 }).then((r) => putProvider(qc, r.provider), () => {})))
              }
            >
              Test all
            </Button>
          </Tip>
        )}
        {data.canManage && (
          <Button size="xs" icon={Plus} onClick={() => setAdding(true)}>
            Add provider
          </Button>
        )}
      </div>
      {list.length === 0 ? (
        <NoProviders canManage={data.canManage} onAdd={() => setAdding(true)} />
      ) : (
        <ul className="flex flex-col px-2 pb-2">
          <AnimatePresence initial={false}>
            {list.map((p, i) => (
              <motion.li
                key={p.id}
                layout
                initial={{ opacity: 0, scale: 0.97, y: -4 }}
                animate={{ opacity: 1, scale: 1, y: 0 }}
                exit={{ opacity: 0, scale: 0.97 }}
                transition={spring}
              >
                <ProviderRow
                  p={p}
                  data={data}
                  names={names}
                  scope={scope}
                  ready={i === 0 || settled.has(list[i - 1]!.id) || !list[i - 1]!.enabled}
                  onSettled={markSettled}
                />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}
      {data.prices && <Prices status={data.prices} canManage={data.canManage} />}
      <ChoiceCards data={data} scope={scope} focus={focus} onAdd={() => setAdding(true)} onFix={() => refreshAi(qc)} />
      <Usage scope={scope} onScopeChange={onScopeChange} />
      <AddProviderDialog open={adding} onOpenChange={setAdding} names={names} firstProvider={!list.some((p) => p.enabled)} />
      <AiDialogHost />
    </div>
  );
}

function NoProviders({ canManage, onAdd }: { canManage: boolean; onAdd(): void }) {
  return (
    <div className="k-rise mx-4 mb-3 flex flex-col items-center gap-2 rounded-md bg-surface-2 px-6 py-6 text-center shadow-[0_0_0_1px_var(--color-line)]">
      <span className="grid size-9 place-items-center rounded-md bg-surface-3 text-fg-muted">
        <Sparkles size={16} />
      </span>
      <p className="text-[13px] text-fg">No AI provider yet</p>
      <p className="max-w-96 text-xs text-pretty text-fg-subtle">
        The assistant and coding tasks need a model to ask. Add OpenAI, OpenRouter, Anthropic or Gemini with a key, or a local server like Ollama through OpenAI with a custom base URL.
      </p>
      {canManage ? (
        <Button size="sm" variant="primary" icon={Plus} onClick={onAdd} className="mt-1">
          Add provider
        </Button>
      ) : (
        <p className="text-xs text-fg-muted">Ask an admin of this instance to add one in Settings → AI.</p>
      )}
    </div>
  );
}

/** Shows the new icon at once, then saves it; a failure puts the old one back (the refresh does). */
async function setProviderIcon(qc: ReturnType<typeof useQueryClient>, p: AIProvider, icon: Icon | null) {
  putProvider(qc, { ...p, customIcon: icon ?? undefined });
  await setComponentIcon(qc, p, icon);
  await refreshAi(qc);
}

function entriesFor(
  p: AIProvider,
  o: { canManage: boolean; scope?: string; names: string[]; test(): void; edit(): void; pickIcon(): void; qc: ReturnType<typeof useQueryClient> },
): MenuEntry[] {
  const admin = o.canManage ? false : "Only admins can change providers";
  const at = parseScope(o.scope);
  const where = at?.id ? ` for this ${at.scope}` : "";
  return [
    { kind: "item", label: "Test connection", icon: Activity, disabled: p.enabled ? false : "It's off: turn it on first", onSelect: o.test },
    { kind: "item", label: "Set as default", icon: Star, disabled: p.isDefault ? "Already the default" : admin, onSelect: () => void setDefaultProvider(o.qc, p) },
    { kind: "item", label: `Use for the assistant${where}`, icon: Bot, onSelect: () => void pickProviderHere(o.qc, p, o.scope) },
    { kind: "item", label: `Use for coding tasks${where}`, icon: Code2, onSelect: () => void pickProviderHere(o.qc, p, o.scope, true) },
    { kind: "separator" },
    { kind: "item", label: "Edit…", icon: Settings2, disabled: admin, onSelect: o.edit },
    { kind: "item", label: "Rename…", icon: Pencil, disabled: admin, onSelect: () => openAiDialog("rename", p) },
    { kind: "item", label: "Change icon…", icon: Smile, disabled: admin, onSelect: o.pickIcon },
    { kind: "item", label: "Reset icon", icon: Undo2, disabled: admin || (!p.customIcon?.kind && `Already ${p.displayName}'s icon`), onSelect: () => void setProviderIcon(o.qc, p, null) },
    { kind: "item", label: "Duplicate…", icon: CopyPlus, disabled: admin, onSelect: () => openAiDialog("duplicate", p, o.names) },
    { kind: "item", label: p.enabled ? "Turn off" : "Turn on", icon: Power, disabled: admin, onSelect: () => void setProviderEnabled(o.qc, p, !p.enabled) },
    { kind: "separator" },
    p.ownKey
      ? { kind: "item", label: "Remove your own key…", icon: KeyRound, onSelect: () => void removeOwnKey(o.qc, p) }
      : { kind: "item", label: "Set your own key…", icon: KeyRound, onSelect: () => openAiDialog("key", p) },
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void copy(p.id, "id") },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: admin, onSelect: () => void deleteProvider(o.qc, p) },
  ];
}

function ProviderRow({
  p,
  data,
  names,
  scope,
  ready,
  onSettled,
}: {
  p: AIProvider;
  data: AIProviders;
  names: string[];
  scope?: string;
  ready: boolean;
  onSettled(id: string): void;
}) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const h = useHealth(p, ready);
  const spinnerDelay = useSetting("ui.feedback.spinner_delay");
  const spinning = useDelayed(h.isFetching, spinnerDelay);
  // A tick or cross on the Test button for ui.feedback.result_duration after a test you asked for.
  const [flash, setFlash] = useState<"ok" | "fail" | null>(null);
  useEffect(() => {
    if (!flash) return;
    const t = setTimeout(() => setFlash(null), getSetting("ui.feedback.result_duration"));
    return () => clearTimeout(t);
  }, [flash]);
  // The next provider's first test starts once this one's settled (or it is off).
  const settledOnce = useRef(false);
  useEffect(() => {
    if (settledOnce.current || !(h.isFetched || !p.enabled)) return;
    settledOnce.current = true;
    onSettled(p.id);
  }, [h.isFetched, p.enabled, onSettled, p.id]);
  const test = async () => {
    setFlash(null);
    const r = await h.refetch();
    setFlash(r.data?.ok ? "ok" : "fail");
  };
  const edit = () => void navigate({ to: "/components/$id", params: { id: p.id }, hash: "configure" });
  const [pickingIcon, setPickingIcon] = useState(false);
  const entries = () => entriesFor(p, { canManage: data.canManage, scope, names, test: () => void test(), edit, pickIcon: () => setPickingIcon(true), qc });
  const menu = useContextMenu(entries);

  const result = h.data;
  const ok = p.enabled && (result ? result.ok : p.available);
  const problem = !p.enabled ? undefined : result && !result.ok ? result.message : p.problem;
  const health = !p.enabled ? "off" : spinning ? "testing" : ok ? "ok" : "fail";
  const healthTip = !p.enabled
    ? "Off: the assistant can't ask it"
    : result
      ? `${result.ok ? "Answered" : "Failed"} ${new Date(h.dataUpdatedAt).toLocaleTimeString()}${result.ok ? ` in ${result.latencyMs} ms` : ""}`
      : p.available
        ? "Answering (not tested from here yet)"
        : "Not answering";
  const host = hostOf(p.baseUrl);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every action is also behind the ⋯ button
    <div onContextMenu={menu} className="group/p rounded-md px-2 py-2 transition-colors duration-150 hover:bg-tint/[0.03]">
      <div className="flex items-center gap-3">
        <span className={cn("transition-[opacity,filter] duration-300", !p.enabled && "opacity-50 grayscale")}>
          <InstanceLogoPicker
            icon={p.icon}
            custom={p.customIcon}
            name={p.name}
            size={32}
            disabled={!data.canManage}
            open={pickingIcon}
            onOpenChange={setPickingIcon}
            onChange={(icon) => void setProviderIcon(qc, p, icon)}
          />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-1.5">
            <span className={cn("truncate text-[13px] font-medium", p.enabled ? "text-fg" : "text-fg-muted")}>{p.name}</span>
            <Tip content={p.isDefault ? "The default provider: asked wherever none is picked" : data.canManage ? "Make it the default" : "Not the default"}>
              <button
                type="button"
                aria-label={p.isDefault ? "Default provider" : `Make ${p.name} the default`}
                aria-pressed={p.isDefault}
                disabled={!data.canManage || p.isDefault}
                onClick={() => void setDefaultProvider(qc, p)}
                className={cn(
                  "grid size-5 place-items-center rounded-full transition-[opacity,scale,color] duration-200 ease-[cubic-bezier(0.34,1.4,0.64,1)] enabled:active:scale-75",
                  p.isDefault ? "text-warning" : "text-fg-faint opacity-0 group-hover/p:opacity-100 focus-visible:opacity-100 enabled:hover:text-warning",
                )}
              >
                <Star size={12} className={cn("transition-[fill] duration-200", p.isDefault && "fill-warning")} />
              </button>
            </Tip>
            {p.ownKey && (
              <Tip content="Your requests use your own key">
                <span className="inline-flex items-center gap-0.5 rounded-full bg-accent/12 px-1.5 text-2xs leading-4 text-accent">
                  <KeyRound size={9} aria-hidden /> your key
                </span>
              </Tip>
            )}
          </div>
          <div className="flex min-w-0 items-center gap-1 text-2xs text-fg-subtle">
            <span className="shrink-0">{p.displayName}</span>
            {host && (
              <>
                <span aria-hidden>·</span>
                <span className="truncate font-mono" title={p.baseUrl}>
                  {host}
                </span>
              </>
            )}
            <span aria-hidden>·</span>
            <Tip content={p.modelsLive ? "Listed by the provider's API just now" : "The configured or built-in list: the provider didn't list its models (off, no key, or it has no models endpoint). Any model id can still be typed."}>
              <span className="shrink-0 tabular">
                {p.models.length} {p.models.length === 1 ? "model" : "models"}
                {p.models.length > 0 && <span className="text-fg-faint">{p.modelsLive ? " · live" : " · fallback list"}</span>}
              </span>
            </Tip>
          </div>
        </div>
        <Tip content={healthTip}>
          <span className="flex w-[72px] shrink-0 items-center justify-end gap-1.5 text-2xs text-fg-subtle tabular" aria-label={healthTip}>
            <SwapLabel
              active={health}
              items={{
                off: "off",
                testing: "testing",
                ok: result?.ok ? `${result.latencyMs} ms` : "ready",
                fail: "failing",
              }}
            />
            <span className="relative grid size-2 place-items-center">
              {health === "testing" ? (
                <SpinnerFill size={10} />
              ) : (
                <>
                  <motion.span
                    key={h.dataUpdatedAt}
                    className={cn("absolute inset-0 rounded-full", health === "ok" ? "bg-live" : health === "fail" ? "bg-danger" : "bg-old")}
                    initial={reduce || !h.dataUpdatedAt ? false : { scale: 1, opacity: 0.6 }}
                    animate={{ scale: 2.6, opacity: 0 }}
                    transition={{ duration: 0.9, ease: "easeOut" }}
                  />
                  <span className={cn("size-2 rounded-full transition-colors duration-300", health === "ok" ? "bg-live" : health === "fail" ? "bg-danger" : "bg-old")} />
                </>
              )}
            </span>
          </span>
        </Tip>
        <Tip content={p.enabled ? "Test connection" : "Turn it on to test it"}>
          <Button size="icon-sm" variant="ghost" aria-label={`Test ${p.name}`} disabled={!p.enabled} onClick={test}>
            <SwapLabel
              // The button shows the network spinner itself (after ui.feedback.spinner_delay); this is the outcome.
              active={flash ?? "idle"}
              items={{ idle: <Activity size={14} />, ok: <Check size={14} className="text-live" />, fail: <X size={14} className="text-danger" /> }}
            />
          </Button>
        </Tip>
        <Tip content={data.canManage ? (p.enabled ? "Turn off" : "Turn on") : "Only admins can turn providers on or off"}>
          <span>
            <Switch checked={p.enabled} disabled={!data.canManage} aria-label={`${p.name} on`} onCheckedChange={(v) => void setProviderEnabled(qc, p, v)} />
          </span>
        </Tip>
        <DropdownMenu align="end" entries={entries()} trigger={<IconButton label={`More for ${p.name}`} icon={MoreHorizontal} size="icon-sm" />} />
      </div>
      <AnimatePresence initial={false}>
        {problem && (
          <motion.div key="problem" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="mt-1.5 ml-11 flex items-start gap-2 rounded-sm bg-danger/8 px-2.5 py-1.5 text-xs text-pretty text-fg">
              <span className="min-w-0 flex-1">{problem}</span>
              {data.canManage && (
                <Button size="xs" variant="ghost" icon={Settings2} onClick={edit} className="-my-0.5">
                  Edit…
                </Button>
              )}
              <Button size="xs" variant="ghost" icon={KeyRound} onClick={() => openAiDialog("key", p)} className="-my-0.5">
                Your key…
              </Button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

/**
 * Where the models' price notes come from (models.dev, D120), how old they
 * are, and Refresh prices for admins. A failed fetch keeps the old prices and
 * says why under the line; right-click for the same actions.
 */
function Prices({ status, canManage }: { status: AIPriceStatus; canManage: boolean }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const spring = useSpring("gentle");
  const line = pricesLine(status);
  const refresh = async () => {
    try {
      const s = await aiApi.refreshPrices();
      qc.setQueriesData<AIProviders>({ queryKey: [...aiKeys.all, "providers"] }, (d) => d && { ...d, prices: s });
      if (!s.error) await refreshAi(qc); // the model lists carry the new notes
    } catch (e) {
      toast({ title: "Couldn't refresh the prices", description: errorText(e), tone: "danger" });
    }
  };
  const admin = canManage ? false : "Only admins can refresh the prices";
  const menu = useContextMenu((): MenuEntry[] => [
    { kind: "item", label: "Refresh prices", icon: RotateCw, disabled: admin, onSelect: () => void refresh() },
    { kind: "separator" },
    { kind: "item", label: "Copy source URL", icon: Copy, disabled: status.source ? false : "No source is set (ai.prices.url)", onSelect: () => void copy(status.source, "URL") },
    { kind: "item", label: "Price settings", icon: Settings2, onSelect: () => void navigate({ to: "/settings", hash: "ai.prices.url" }) },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; Refresh prices is also a button
    <div onContextMenu={menu} className="mx-4 mb-2">
      <div className="flex h-7 items-center gap-2 text-2xs text-fg-subtle">
        <Tag size={11} aria-hidden className="shrink-0" />
        <Tip content={line.detail ?? "Shown next to each model in the pickers, per million tokens in and out. Turn them off per provider with Show prices (showPricing)."}>
          <span className="min-w-0 flex-1 truncate tabular">{line.text}</span>
        </Tip>
        {canManage && (
          <Tip content="Fetch the price catalog again now (ai.prices.url)">
            <Button size="xs" variant="ghost" icon={RotateCw} onClick={refresh} className="-mr-1.5">
              Refresh prices
            </Button>
          </Tip>
        )}
      </div>
      <AnimatePresence initial={false}>
        {line.problem && (
          <motion.div key="problem" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <p className="mt-0.5 rounded-sm bg-danger/8 px-2.5 py-1.5 text-xs text-pretty text-fg">{line.problem}</p>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

/** First day of the month after "2026-12", in UTC: "Jan 1". */
function resetDay(month: string) {
  const [y, m] = month.split("-").map(Number);
  const d = new Date(Date.UTC(y!, m!, 1));
  return d.toLocaleDateString(undefined, { month: "short", day: "numeric", timeZone: "UTC" });
}

/** This month's tokens against ai.spend.monthly_tokens, like Apple's capacity gauge. Usage is per workspace. */
function Usage({ scope, onScopeChange }: AiCardContext) {
  const at = parseScope(scope);
  const spring = useSpring("gentle");
  const limit = useNumberSetting("ai.spend.monthly_tokens", 0);
  const ws = at?.scope === "workspace" ? at.id : undefined;
  const chain = chainOf(scope);
  const status = useQuery({ queryKey: aiKeys.status(chain), queryFn: () => aiApi.status(chain), enabled: !!ws, staleTime: 30_000 });
  const projects = useQuery({ ...projectsQuery, enabled: !ws });
  if (!ws) {
    const project = at?.scope === "project" ? projects.data?.projects.find((p) => p.id === at.id) : undefined;
    const target = project?.workspaceId ?? projects.data?.projects[0]?.workspaceId;
    return (
      <div className="mx-4 mb-3 flex items-center gap-3 rounded-md px-3 py-2 text-xs text-fg-subtle shadow-[0_0_0_1px_var(--color-line)]">
        <span className="flex-1 text-pretty">Token use and the monthly limit are per workspace. Edit these settings for a workspace to see this month's use and set its limit.</span>
        {target && (
          <Button size="xs" variant="ghost" onClick={() => onScopeChange(`workspace:${target}`)}>
            Edit for the workspace
          </Button>
        )}
      </div>
    );
  }
  const u = status.data?.usage;
  const used = u ? u.inputTokens + u.outputTokens : 0;
  const cap = limit || status.data?.monthlyTokenLimit || 0;
  const frac = cap ? Math.min(1, used / cap) : 0;
  const tone = frac >= 0.9 ? "bg-danger" : frac >= 0.75 ? "bg-warning" : "bg-accent";
  const breakdown = u ? `Input ${u.inputTokens.toLocaleString()} · output ${u.outputTokens.toLocaleString()} · cache reads ${u.cacheReadTokens.toLocaleString()} (not counted) · ${u.turns} model turns` : undefined;
  return (
    <div className="mx-4 mb-3 rounded-md px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-baseline gap-2 text-xs">
        <span className="font-medium text-fg-muted">This month</span>
        <span className="flex-1" />
        {status.isPending ? (
          <Skeleton className="h-3.5 w-32" />
        ) : status.error ? (
          <span className="text-danger">{errorText(status.error)}</span>
        ) : (
          <Tip content={breakdown}>
            <span className="text-fg tabular">
              {formatHuman(used, "tokens")}
              <span className="text-fg-subtle"> {cap ? `of ${formatHuman(cap, "tokens")} tokens` : "tokens · no limit"}</span>
            </span>
          </Tip>
        )}
      </div>
      <meter className="sr-only" aria-label="Tokens used this month" min={0} max={cap || used || 1} value={used} />
      <div aria-hidden className="mt-2 h-1.5 overflow-hidden rounded-full bg-tint/[0.07]">
        <motion.div className={cn("h-full w-full origin-left rounded-full transition-colors duration-300", tone)} initial={{ scaleX: 0 }} animate={{ scaleX: cap ? frac : 0 }} transition={spring} />
      </div>
      <p className="mt-1.5 text-2xs text-fg-subtle">
        {u ? `Resets ${resetDay(u.month)} (UTC).` : "Nothing used yet this month."} {frac >= 1 ? "The limit is reached: the assistant stops until then, or raise the limit below." : ""}
      </p>
    </div>
  );
}
