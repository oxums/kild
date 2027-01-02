// Add provider: pick a type (big logo tiles, the four built-ins first), fill a
// compact form (name, base URL with presets, API key with a link to where to get
// one, default toggle, the rest under More options), then Kild creates it and
// asks it right away, so you see whether the key and URL work before you leave.
// The steps slide like a navigation stack and the dialog's height springs
// between them, so nothing jumps (fix-layout-shift: animate size changes).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowUpRight, ChevronLeft, ChevronRight, Plus, RotateCw, Settings2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { ComponentCatalogItem, ComponentInstance, Icon, JsonSchema } from "@/api/types";
import { InstanceLogo, InstanceLogoPicker } from "@/components/InstanceLogo";
import { SchemaForm } from "@/forms/SchemaForm";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { aiApi, type AITestResult } from "./api";
import { pickProviderHere, refreshAi } from "./actions";
import type { AddRequest, Prefill } from "./add-request";
import { SecretInput, TestResult } from "./dialogs";
import { putProvider, useAiProviders } from "./hooks";
import { BASE_URL_PRESETS, fieldsOf, KEY_PAGES, nextName, orderCatalog, typeOf } from "./logic";

/** Springs its height to its content's, so steps of different sizes don't jump. */
function AutoHeight({ children }: { children: ReactNode }) {
  const spring = useSpring("gentle");
  const ref = useRef<HTMLDivElement>(null);
  const [h, setH] = useState<number | "auto">("auto");
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setH(el.offsetHeight));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  return (
    // overflow-clip, not hidden: a hidden box can still be scrolled (autofocus did, shifting the form left).
    <motion.div animate={{ height: h }} initial={false} transition={spring} className="-mx-1 overflow-clip px-1 pb-1">
      <div ref={ref}>{children}</div>
    </motion.div>
  );
}

type Step =
  | { kind: "pick" }
  | { kind: "form"; item: ComponentCatalogItem }
  | { kind: "done"; item: ComponentCatalogItem; made: ComponentInstance; config: Record<string, unknown>; result?: AITestResult; note?: string };

export function AddProviderDialog({ request, onClose, names, firstProvider }: { request: AddRequest | null; onClose(): void; names: string[]; firstProvider: boolean }) {
  const open = !!request;
  const [last, setLast] = useState(request); // what it shows while it closes
  if (request && request !== last) setLast(request);
  const catalog = useQuery({ queryKey: [...qk.components, "catalog"], queryFn: () => api.componentCatalog(), enabled: open, staleTime: 60_000 });
  const [at, setStep] = useState<Step | null>(null);
  const [dir, setDir] = useState<1 | -1>(1);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const go = (s: Step, d: 1 | -1 = 1) => {
    setDir(d);
    setStep(s);
  };
  const close = (o: boolean) => {
    if (o) return;
    onClose();
    setTimeout(() => setStep(null), 200); // after the exit animation
  };
  const items = orderCatalog(catalog.data ?? []);
  const given = last?.prefill;
  const first = given && items.find((i) => i.component === given.component);
  const step: Step = at ?? (first ? { kind: "form", item: first } : { kind: "pick" });
  const prefill = at ? undefined : given;
  const title = step.kind === "done" ? `${step.made.name} is added` : given && !at ? `Use ${given.service} as Kild's assistant` : step.kind === "form" ? `Add ${step.item.displayName}` : "Add an AI provider";
  const dx = reduce ? 0 : 40;
  return (
    <Dialog open={open} onOpenChange={close} size="md" title={title}>
      <AutoHeight>
        <AnimatePresence initial={false} mode="popLayout" custom={dir}>
          <motion.div
            key={step.kind}
            custom={dir}
            variants={{
              in: (d: number) => ({ x: d * dx, opacity: 0, filter: "blur(2px)" }),
              on: { x: 0, opacity: 1, filter: "blur(0px)" },
              out: (d: number) => ({ x: -d * dx, opacity: 0, filter: "blur(2px)", transition: { duration: 0.12 } }),
            }}
            initial="in"
            animate="on"
            exit="out"
            transition={spring}
          >
            {step.kind === "pick" ? (
              <Picker items={items} loading={catalog.isPending} error={catalog.error} retry={() => void catalog.refetch()} onPick={(item) => go({ kind: "form", item })} />
            ) : step.kind === "form" ? (
              <ProviderForm item={step.item} prefill={prefill} names={names} firstProvider={firstProvider} onBack={() => go({ kind: "pick" }, -1)} onMade={(made, config, result, note) => go({ kind: "done", item: step.item, made, config, result, note })} />
            ) : (
              <Done step={step} wanted={!!given} onClose={() => close(false)} onResult={(result, note) => setStep({ ...step, result: result ?? step.result, note })} />
            )}
          </motion.div>
        </AnimatePresence>
      </AutoHeight>
    </Dialog>
  );
}

function Picker({ items, loading, error, retry, onPick }: { items: ComponentCatalogItem[]; loading: boolean; error: unknown; retry(): void; onPick(i: ComponentCatalogItem): void }) {
  if (loading)
    return (
      <div className="grid grid-cols-2 gap-2">
        {[0, 1, 2, 3].map((i) => (
          <Skeleton key={i} className="h-[76px] w-full" />
        ))}
      </div>
    );
  if (error)
    return (
      <div className="flex items-center gap-3 rounded-sm bg-danger/10 px-3 py-2.5 text-xs">
        <span className="flex-1">Couldn't load the provider types. {errorText(error)}</span>
        <Button size="xs" icon={RotateCw} onClick={retry}>
          Retry
        </Button>
      </div>
    );
  if (!items.length)
    return (
      <p className="text-xs text-fg-subtle">
        This build ships no AI provider components. Install one as a drop-in package (Components → Packages), or update Kild: `kild update`.
      </p>
    );
  return (
    <div className="grid grid-cols-2 gap-2">
      {items.map((it, i) => (
        <motion.button
          key={it.component}
          type="button"
          // The first tile takes focus, so Enter picks it straight away.
          // oxlint-disable-next-line jsx-a11y/no-autofocus
          autoFocus={i === 0}
          onClick={() => onPick(it)}
          initial={{ opacity: 0, y: 6 }}
          animate={{ opacity: 1, y: 0 }}
          transition={{ type: "spring", duration: 0.4, bounce: 0.3, delay: i * 0.03 }}
          className="group flex items-start gap-3 rounded-md bg-surface-2 p-3 text-left shadow-[0_0_0_1px_var(--color-line)] transition-[box-shadow,background-color,scale] duration-150 ease-out hover:bg-surface-3 hover:shadow-[0_0_0_1px_var(--color-line-strong)] active:scale-[0.98] k-ring"
        >
          <InstanceLogo icon={it.icon} name={it.displayName} size={36} />
          <span className="min-w-0 flex-1">
            <span className="flex items-center gap-1 text-[13px] font-medium text-fg">
              {it.displayName}
              <ChevronRight size={13} className="text-fg-faint transition-transform duration-150 group-hover:translate-x-0.5" />
            </span>
            <span className="mt-0.5 line-clamp-2 text-2xs leading-4 text-fg-subtle">{it.description ?? it.component}</span>
          </span>
        </motion.button>
      ))}
    </div>
  );
}

/** The schema without the fields the compact form shows itself. */
function rest(schema: JsonSchema, skip: (string | undefined)[]): JsonSchema {
  return { ...schema, required: schema.required?.filter((k) => !skip.includes(k)), properties: Object.fromEntries(Object.entries(schema.properties ?? {}).filter(([k]) => !skip.includes(k))) };
}

function ProviderForm({
  item,
  prefill,
  names,
  firstProvider,
  onBack,
  onMade,
}: {
  item: ComponentCatalogItem;
  prefill?: Prefill;
  names: string[];
  firstProvider: boolean;
  onBack(): void;
  onMade(c: ComponentInstance, config: Record<string, unknown>, r?: AITestResult, note?: string): void;
}) {
  const qc = useQueryClient();
  const ids = { name: useId(), url: useId(), key: useId() };
  const type = typeOf(item.component);
  const f = fieldsOf(item.schema);
  const presets = BASE_URL_PRESETS[type] ?? [];
  const [name, setName] = useState(() => nextName(prefill?.service ?? item.displayName, names));
  const [url, setUrl] = useState(() => prefill?.url ?? String((f.baseUrl && item.defaults[f.baseUrl]) ?? presets[0]?.url ?? ""));
  const [key, setKey] = useState("");
  const [isDefault, setIsDefault] = useState(firstProvider || !!prefill);
  const [icon, setIcon] = useState<Icon | null>(prefill?.icon ?? null);
  const [more, setMore] = useState(false);
  const [extra, setExtra] = useState<Record<string, unknown>>(() => ({ ...item.defaults, ...prefill?.config }));
  const [error, setError] = useState<string | null>(null);
  const spring = useSpring("gentle");
  const others = rest(item.schema, [f.baseUrl, f.key]);
  const hasMore = Object.keys(others.properties ?? {}).length > 0;
  const keyPage = KEY_PAGES[type];
  const urlBad = !!url && !/^(https?|kild):\/\/[^\s]+$/i.test(url.trim());

  const create = async () => {
    setError(null);
    const config: Record<string, unknown> = { ...extra };
    if (f.baseUrl) config[f.baseUrl] = url.trim();
    const secret: Record<string, unknown> = f.key && key.trim() ? { [f.key]: key.trim() } : {};
    try {
      const made = await api.createComponent({ component: item.component, name: name.trim(), config: { ...config, ...secret }, isDefault, icon: icon ?? undefined });
      await refreshAi(qc);
      try {
        let r = await aiApi.test(made.id);
        // Another server than the provider's own seldom has the built-in default: take one it has.
        const own = f.model && r.provider.modelsLive && r.provider.defaultModel === item.defaults[f.model] && url.trim() !== item.defaults[f.baseUrl!] ? r.provider.models.find((m) => m.id !== r.provider.defaultModel) : undefined;
        if (!r.ok && own) {
          config[f.model!] = own.id;
          await api.configureComponent(made.id, config);
          r = await aiApi.test(made.id);
          await refreshAi(qc);
        }
        putProvider(qc, r.provider);
        onMade(made, config, r);
      } catch (e) {
        onMade(made, config, undefined, `It was added, but the test couldn't run: ${errorText(e)}`);
      }
    } catch (e) {
      setError(errorText(e));
    }
  };
  const ok = !!name.trim() && !urlBad;
  return (
    <form
      className="flex flex-col gap-3"
      onSubmit={(e) => {
        e.preventDefault();
        if (ok) void create();
      }}
    >
      <div className="flex items-center gap-3">
        <InstanceLogoPicker icon={item.icon} custom={icon ?? undefined} onChange={setIcon} name={name.trim() || item.displayName} size={36} />
        <Field label="Name" htmlFor={ids.name} className="flex-1" hint={prefill ? undefined : "Tell several of one type apart, e.g. “OpenAI (team)” and “OpenAI (personal)”."}>
          {/* oxlint-disable-next-line jsx-a11y/no-autofocus -- the step opens to type this */}
          <Input id={ids.name} autoFocus value={name} onChange={(e) => setName(e.target.value)} className="h-8 text-[13px]" />
        </Field>
      </div>
      {prefill && <p className="rounded-md bg-warning/10 px-3 py-2 text-xs text-pretty text-warning">Whoever can change {prefill.service} can read what people ask, and answer in its place.</p>}
      {f.baseUrl && (
        <Field label="Base URL" htmlFor={ids.url} error={urlBad ? "Use a full URL that starts with http:// or https://, e.g. http://localhost:11434/v1." : undefined} hint={item.schema.properties?.[f.baseUrl]?.description}>
          <Input id={ids.url} mono spellCheck={false} value={url} onChange={(e) => setUrl(e.target.value)} className="h-8 text-xs" />
          {presets.length > 1 && !prefill && (
            <fieldset className="flex flex-wrap gap-1" aria-label="Base URL presets">
              {presets.map((p) => (
                <button
                  key={p.url}
                  type="button"
                  aria-pressed={url === p.url}
                  onClick={() => setUrl(p.url)}
                  className={cn(
                    "h-6 rounded-full px-2 text-2xs transition-[background-color,color,scale] duration-150 active:scale-95 k-ring",
                    url === p.url ? "bg-accent/15 text-accent" : "bg-tint/[0.05] text-fg-muted hover:bg-tint/[0.09] hover:text-fg",
                  )}
                >
                  {p.label}
                </button>
              ))}
            </fieldset>
          )}
        </Field>
      )}
      {f.key && (
        <Field
          label="API key"
          htmlFor={ids.key}
          hint={
            prefill ? (
              "Only if you gave the service one."
            ) : keyPage ? (
              <a href={keyPage} target="_blank" rel="noreferrer" className="inline-flex items-center gap-0.5 underline decoration-fg-faint underline-offset-2 hover:text-fg">
                Get a key at {new URL(keyPage).hostname} <ArrowUpRight size={10} aria-hidden />
              </a>
            ) : (
              "Local servers (Ollama, LM Studio) usually need none."
            )
          }
        >
          <SecretInput id={ids.key} value={key} onChange={setKey} placeholder={keyPage && !prefill ? "Paste the key" : "Optional"} />
        </Field>
      )}
      <div className="flex items-center gap-3 rounded-sm bg-surface-2 px-3 py-2 shadow-[0_0_0_1px_var(--color-line)]">
        <span className="flex-1">
          <span className="block text-[13px] text-fg">Make it the default</span>
          <span className="block text-2xs text-fg-subtle">Asked wherever no provider is picked in Settings → AI.</span>
        </span>
        <Switch checked={isDefault} onCheckedChange={setIsDefault} aria-label="Make it the default provider" />
      </div>
      {hasMore && (
        <div>
          <button type="button" aria-expanded={more} onClick={() => setMore((m) => !m)} className="inline-flex items-center gap-1 text-xs text-fg-subtle transition-colors hover:text-fg">
            <ChevronRight size={12} className={cn("transition-transform duration-200 ease-[cubic-bezier(0.34,1.4,0.64,1)]", more && "rotate-90")} />
            More options
          </button>
          <AnimatePresence initial={false}>
            {more && (
              <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
                <div className="pt-2">
                  <SchemaForm schema={others} value={extra} onChange={setExtra} />
                </div>
              </motion.div>
            )}
          </AnimatePresence>
        </div>
      )}
      <TestResult r={error ? { ok: false, message: error } : null} />
      <div className="mt-1 flex items-center gap-2 border-t border-line pt-3">
        <Button variant="ghost" size="sm" icon={ChevronLeft} onClick={onBack} className="-ml-1.5">
          Back
        </Button>
        <span className="flex-1" />
        <Button type="submit" variant="primary" size="sm" icon={Plus} disabled={!ok}>
          Add and test
        </Button>
      </div>
    </form>
  );
}

function Done({ step, wanted, onClose, onResult }: { step: Extract<Step, { kind: "done" }>; /** It was added to be the assistant. */ wanted: boolean; onClose(): void; onResult(r: AITestResult | undefined, note?: string): void }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const { made, result, item, config, note } = step;
  const f = fieldsOf(item.schema);
  const models = result?.provider.models ?? [];
  const now = useAiProviders(undefined).data;
  const other = wanted && result?.ok ? now?.items.find((p) => p.id === now.assistant.provider && p.id !== made.id) : undefined;
  const [model, setModel] = useState(result?.provider.defaultModel ?? "");
  const retest = async () => {
    try {
      const r = await aiApi.test(made.id);
      putProvider(qc, r.provider);
      onResult(r);
    } catch (e) {
      onResult(undefined, `The test couldn't run: ${errorText(e)}`);
    }
  };
  const pickModel = async (m: string) => {
    setModel(m);
    if (!f.model) return;
    try {
      await api.configureComponent(made.id, { ...config, [f.model]: m });
      await refreshAi(qc);
    } catch (e) {
      onResult(undefined, `Couldn't save the default model: ${errorText(e)}`);
    }
  };
  return (
    <div className="flex flex-col gap-3">
      <div className="flex items-center gap-3">
        <InstanceLogo icon={item.icon} custom={made.icon} name={made.name} size={36} />
        <div className="min-w-0 flex-1">
          <div className="truncate text-[13px] font-medium text-fg">{made.name}</div>
          <div className="truncate font-mono text-2xs text-fg-subtle">{made.id}</div>
        </div>
      </div>
      <TestResult r={note ? { ok: false, message: note } : (result ?? { ok: false, message: "It was added, but Kild couldn't ask it yet. Test it again in a moment." })} />
      {result?.ok && f.model && models.length > 0 && (
        <Field label="Default model" hint="Asked when nobody picks a model. Change it any time in Settings → AI.">
          <Select
            aria-label="Default model"
            value={model}
            onChange={(v) => void pickModel(v)}
            items={models.map((m) => ({ value: m.id, label: m.name || m.id, hint: m.id !== m.name ? m.id : undefined }))}
          />
        </Field>
      )}
      {other && (
        <div className="k-rise flex items-center gap-3 rounded-sm bg-surface-2 px-3 py-2 text-xs shadow-[0_0_0_1px_var(--color-line)]">
          <span className="min-w-0 flex-1">The assistant still asks {other.name}.</span>
          <Button size="xs" onClick={() => pickProviderHere(qc, result!.provider, undefined)}>
            Ask {made.name}
          </Button>
        </div>
      )}
      <div className="mt-1 flex items-center gap-2 border-t border-line pt-3">
        <Button variant="ghost" size="sm" icon={Settings2} onClick={() => void navigate({ to: "/components/$id", params: { id: made.id }, hash: "configure" })}>
          Open configuration
        </Button>
        <span className="flex-1" />
        {(!result?.ok || note) && (
          <Button size="sm" icon={RotateCw} onClick={retest}>
            Test again
          </Button>
        )}
        <Button variant="primary" size="sm" onClick={onClose}>
          Done
        </Button>
      </div>
    </div>
  );
}
