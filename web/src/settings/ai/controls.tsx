// The AI settings' controls (def.widget): provider picker, model combobox and
// effort segments. Settings → AI shows them inside the Assistant, Coding
// tasks and Query writer cards (ChoiceCards.tsx, `wide`); a setting row renders them too.
//
// The model field is the WAI-ARIA APG "editable combobox with list autocomplete"
// (w3.org/WAI/ARIA/apg/patterns/combobox): free text is always allowed (a model
// the list doesn't know, a fine-tune, a new release), suggestions filter as you
// type (id and name), Up/Down move, Enter or a click picks, Escape closes.
import { Autocomplete as Base } from "@base-ui/react/autocomplete";
import { Info } from "lucide-react";
import { motion } from "motion/react";
import { useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import type { Change } from "../screen-controls";
import type { SettingDef } from "../types";
import type { AIModel } from "./api";
import { InstanceLogo } from "@/components/InstanceLogo";
import { PREFIX, useAiProviders, familyOf, useSelectedProvider, useStringSetting } from "./hooks";
import { contextLabel, defaultProvider, effortOptions, matchModel, modelEffortLevels, pickProvider, providerOptions, selectedModel, sortModels } from "./logic";

interface Props {
  def: SettingDef;
  value: unknown;
  onChange: Change;
  id: string;
  scope?: string;
  /** Fill the width the parent gives (the cards); otherwise a row's fixed width. */
  wide?: boolean;
}

export function AiWidget(p: Props) {
  return p.def.widget === "ai-provider" ? <ProviderControl {...p} /> : p.def.widget === "ai-model" ? <ModelControl {...p} /> : <EffortControl {...p} />;
}

function Loading() {
  return <Skeleton className="h-8 w-56" />;
}

function ProviderControl({ def, value, onChange, scope, wide }: Props) {
  const q = useAiProviders(scope);
  const assistant = useStringSetting("ai.instance");
  const v = typeof value === "string" ? value : "";
  if (!q.data) return q.isPending ? <Loading /> : <span className="text-xs text-fg-subtle">Providers didn't load</span>;
  const items = q.data.items;
  const inherit = familyOf(def.key) !== "assistant" ? { label: "Same as assistant", provider: pickProvider(items, assistant) } : { label: "Default", provider: defaultProvider(items) };
  const opts = providerOptions(items, v, inherit);
  return (
    <Select
      aria-label={def.title}
      className={wide ? "w-full max-w-80" : "w-72"}
      value={v}
      onChange={(x) => onChange(x)}
      items={opts.map((o) => ({
        value: o.value,
        label: o.label, // one line, like every other select: the badge says off, failing or missing
        badge: o.badge,
        badgeTone: o.badgeTone,
        disabled: o.disabled,
        icon: o.provider ? <InstanceLogo icon={o.provider.icon} custom={o.provider.customIcon} name={o.provider.displayName} size={16} /> : undefined,
      }))}
    />
  );
}

function ModelControl({ def, value, onChange, id, scope, wide }: Props) {
  const q = useAiProviders(scope);
  const density = useSetting("ui.menu.density");
  const use = familyOf(def.key);
  const provider = useSelectedProvider(q.data?.items, use);
  const assistantModel = useStringSetting("ai.model");
  const assistantProvider = useSelectedProvider(q.data?.items, "assistant");
  const v = typeof value === "string" ? value : "";
  const [text, setText] = useState<string | null>(null);
  // Enter on a highlighted suggestion is the list's; Enter on free text commits it.
  const highlighted = useRef<string | undefined>(undefined);
  const shown = text ?? v;
  const commit = (t: string) => {
    setText(null);
    if (t.trim() !== v) onChange(t.trim());
  };
  if (q.isPending) return <Loading />;
  const models = sortModels(provider?.models ?? []);
  const sameAsAssistant = use !== "assistant" && provider?.id === assistantProvider?.id;
  const inherited = sameAsAssistant && assistantModel ? assistantModel : provider?.defaultModel;
  const placeholder = sameAsAssistant ? `Same as assistant${inherited ? ` (${inherited})` : ""}` : inherited ? `Default (${inherited})` : "Provider default";
  const byId = new Map(models.map((m) => [m.id, m]));
  const filtered = text === null || !text.trim() ? models : models.filter((m) => matchModel(m, text));
  const note = !provider
    ? "Pick a provider first."
    : !models.length
      ? `${provider.name} lists no models${provider.enabled ? "" : " while it is off"}. Type a model id.`
      : provider.modelsLive
        ? undefined
        : "Fallback list: the provider didn't list its models. Any id can be typed.";
  return (
    <div className={cn("flex items-center gap-1.5", wide && "w-full min-w-0")}>
      <Base.Root
        items={models.map((m) => m.id)}
        filteredItems={filtered.map((m) => m.id)}
        value={shown}
        openOnInputClick
        onItemHighlighted={(x) => {
          highlighted.current = x;
        }}
        onValueChange={(x, d) => (d.reason === "item-press" ? commit(x) : setText(x))}
      >
        <Base.Input
          render={
            <Input
              id={id}
              mono
              autoComplete="off"
              spellCheck={false}
              aria-label={def.title}
              placeholder={placeholder}
              className={cn("h-8 text-xs", wide ? "w-full" : "w-80")}
              onBlur={(e) => text !== null && commit(e.currentTarget.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter" && !highlighted.current) commit(e.currentTarget.value);
                if (e.key === "Escape" && text !== null) setText(null);
              }}
            />
          }
        />
        <Base.Portal>
          <Base.Positioner sideOffset={4} collisionPadding={8} className="z-[60] outline-none">
            <Base.Popup
              className={cn(
                "k-no-ring flex max-h-[min(var(--available-height),26rem)] w-[max(var(--anchor-width),28rem)] max-w-(--available-width) origin-(--transform-origin) flex-col overflow-hidden rounded-md border border-line bg-overlay p-1 text-fg shadow-pop backdrop-blur-xl outline-none",
                "transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)]",
                "data-starting-style:scale-95 data-starting-style:opacity-0 data-ending-style:opacity-0 data-ending-style:duration-[calc(100ms*var(--k-dur,1))]",
                !note && "not-has-[[role=option]]:hidden",
              )}
            >
              <Base.List className="min-h-0 overflow-y-auto overscroll-contain">
                {(mid: string) => {
                  const m = byId.get(mid);
                  return (
                    <Base.Item
                      key={mid}
                      value={mid}
                      className={cn(
                        "flex cursor-default items-center gap-2 rounded-sm px-2 outline-none select-none data-highlighted:bg-tint/[0.08]",
                        density === "comfortable" ? "min-h-[34px]" : "min-h-[30px]",
                        mid === v && "bg-accent/[0.12]",
                      )}
                    >
                      <ModelRow m={m} id={mid} />
                    </Base.Item>
                  );
                }}
              </Base.List>
              {note && <p className="border-t border-line px-2 pt-1.5 pb-1 text-2xs text-pretty text-fg-subtle">{note}</p>}
            </Base.Popup>
          </Base.Positioner>
        </Base.Portal>
      </Base.Root>
      {v && provider && models.length > 0 && !byId.has(v) && (
        <Tip content={`${provider.name} doesn't list “${v}”. It is still sent as typed; check the spelling if requests fail.`}>
          <Info size={13} className="shrink-0 text-warning" aria-label="Model not in the provider's list" />
        </Tip>
      )}
    </div>
  );
}

/** The name is never cut: it wraps if it must; the id and the note (price, stage) go on the line under it. */
function ModelRow({ m, id }: { m?: AIModel; id: string }) {
  const sub = [m?.name && m.name !== id ? id : "", m?.note ?? ""].filter(Boolean);
  return (
    <span className="flex min-w-0 flex-1 items-center gap-2 py-1">
      <span className="flex min-w-0 flex-1 flex-col">
        <span className="text-[13px] [overflow-wrap:anywhere]">{m?.name || id}</span>
        {sub.length > 0 && (
          <span className="flex min-w-0 items-baseline gap-1.5 text-2xs text-fg-subtle">
            {m?.name && m.name !== id && <span className="min-w-0 truncate font-mono">{id}</span>}
            {m?.note && (
              <span title={m.note} className={cn("shrink-0", m.name && m.name !== id && "before:mr-1.5 before:content-['·']")}>
                {m.note}
              </span>
            )}
          </span>
        )}
      </span>
      {m?.default && <span className="shrink-0 rounded-full bg-accent/14 px-1.5 text-2xs leading-4 font-medium text-accent">default</span>}
      {m && contextLabel(m) && <span className="shrink-0 font-mono text-2xs text-fg-subtle tabular">{contextLabel(m)}</span>}
    </span>
  );
}

function EffortControl({ def, value, onChange, scope }: Props) {
  const q = useAiProviders(scope);
  const use = familyOf(def.key);
  const provider = useSelectedProvider(q.data?.items, use);
  const assistantProvider = useSelectedProvider(q.data?.items, "assistant");
  const assistantModel = useStringSetting("ai.model");
  const ownModel = useStringSetting(`${PREFIX[use]}model`);
  const spring = useSpring("snappy");
  const v = typeof value === "string" ? value : "";
  if (q.isPending) return <Loading />;
  const same = use !== "assistant" && provider?.id === assistantProvider?.id;
  const label = same ? "Same" : "Default";
  // The model this scope asks, as the model picker resolves it; its levels drive the segments.
  const modelId = ownModel || (same ? assistantModel : "");
  const model = selectedModel(provider, modelId);
  const levels = modelEffortLevels(provider, modelId);
  const modelHasNone = !!model?.effortLevels && !levels.length;
  // Segments need a non-empty value: "~" stands for "" (inherit).
  const opts = effortOptions(levels, v, label).map((o) => ({
    value: o.value || "~",
    label: o.label,
    title: o.value ? (o.value === provider?.defaultEffort ? `${o.label} (the provider's default)` : undefined) : same ? "The assistant's effort (ai.effort)" : `The provider's own${provider?.defaultEffort ? `: ${provider.defaultEffort}` : ""}`,
  }));
  const none = !levels.length && v === (def.default ?? "");
  // A new level set (another model or provider) springs in; the h-8 row keeps the setting row's height.
  return (
    <div className="flex h-8 items-center">
      <motion.div
        key={none ? "none" : levels.join(" ")}
        initial={{ opacity: 0, scale: 0.97, filter: "blur(2px)" }}
        animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
        transition={spring}
        className="origin-right"
      >
        {none ? (
          <Tip
            content={
              !provider
                ? "Pick a provider first."
                : modelHasNone
                  ? `${model?.name || modelId} has no effort setting: it decides how long to think itself. Pick another model to set one.`
                  : `${provider.name} (${provider.displayName}) has no effort setting: it decides how long to think itself.`
            }
          >
            <span className="inline-flex h-7 items-center gap-1.5 rounded-full px-2.5 text-xs text-fg-subtle shadow-[0_0_0_1px_var(--color-line)]">
              <Info size={12} aria-hidden /> {modelHasNone ? "This model has no effort setting" : "Not supported"}
            </span>
          </Tip>
        ) : (
          <Segmented size="sm" aria-label={def.title} value={v || "~"} onChange={(x) => onChange(x === "~" ? "" : x)} items={opts} />
        )}
      </motion.div>
    </div>
  );
}
