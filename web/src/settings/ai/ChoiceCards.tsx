// Settings → AI: what the assistant and coding tasks ask (provider, model,
// effort), edited right in their cards. The six ai.* / ai.coding.* settings
// have no rows of their own (SettingsScreen `covers`): a search hit shows
// these cards with the matching control marked, and a #ai.model link reveals
// and focuses that control.
//
// Research it follows:
// - Zed (zed.dev/docs/ai/agent-settings): one agent.default_model, and
//   per-feature models (inline assistant, commit messages…) that fall back to
//   it when unset. VS Code (code.visualstudio.com/docs/copilot/language-models):
//   chat.defaultModel plus inlineChat.defaultModel. Raycast
//   (manual.raycast.com/ai/quick-ai): a Default Models section, one row per
//   surface, custom commands inherit. So: the assistant is the default, coding
//   tasks say "Same as assistant" until you choose otherwise.
// - "Multi-Field Inline Edit" (Scott & Neil, Designing Web Interfaces, ch. 1):
//   edit where you read, no separate form further down.
// - NN/g progressive disclosure (nngroup.com/articles/progressive-disclosure):
//   coding tasks' three controls only open once they differ from the assistant.
import { Bot, Code2, Link2, Plus, Power, RotateCcw, RotateCw } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { parseScope, settingPath, targetOf } from "../links";
import { resetSetting, writeSetting } from "../screen-write";
import { sourceStyle, sourceTip } from "../source-style";
import { resolvedSetting, settingDef, sourceOf, useResolvedSetting, useSettingDef } from "../store";
import type { AIProviders } from "./api";
import { setProviderEnabled } from "./actions";
import { InstanceLogo } from "@/components/InstanceLogo";
import { AiWidget } from "./controls";
import { useStringSetting } from "./hooks";
import { pickProvider } from "./logic";

const ASSISTANT = ["ai.instance", "ai.model", "ai.effort"] as const;
const CODING = ["ai.coding.instance", "ai.coding.model", "ai.coding.effort"] as const;
const LABELS = ["Provider", "Model", "Effort"] as const;
/** The settings these cards edit (SettingsScreen lists no rows for them). */
export const AI_CHOICE_KEYS: readonly string[] = [...ASSISTANT, ...CODING];

/**
 * Where key is written from this screen, and whether it is set right there (so Reset applies).
 * In render, pass r and def from their hooks: the React Compiler caches this call by its
 * arguments, so a store read in here kept the value from the first render (the control
 * snapped back after every change).
 */
function placeOf(key: string, scope: string | undefined, r = resolvedSetting(key), def = settingDef(key)) {
  const at = def ? targetOf(def, parseScope(scope)) : undefined;
  const here = !!at && r?.source === "override" && r.ref?.scope === at.scope && (!at.id || r.ref.id === at.id);
  return { def, r, at, here, value: r?.value !== undefined ? r.value : def?.default };
}

export function ChoiceCards({ data, scope, focus, onAdd, onFix }: { data: AIProviders; scope?: string; focus?: ReadonlySet<string>; onAdd(): void; onFix(): void }) {
  if (!data.items.length) return null;
  return (
    <div className="mx-4 mb-3 flex flex-col gap-2">
      <ChoiceCard data={data} scope={scope} focus={focus} onAdd={onAdd} onFix={onFix} />
      <ChoiceCard coding data={data} scope={scope} focus={focus} onAdd={onAdd} onFix={onFix} />
    </div>
  );
}

function ChoiceCard({ coding = false, data, scope, focus, onAdd, onFix }: { coding?: boolean; data: AIProviders; scope?: string; focus?: ReadonlySet<string>; onAdd(): void; onFix(): void }) {
  const qc = useQueryClient();
  const spring = useSpring("gentle");
  const keys = coding ? CODING : ASSISTANT;
  const inst = useStringSetting("ai.instance");
  const model = useStringSetting("ai.model");
  const effort = useStringSetting("ai.effort");
  const cInst = useStringSetting("ai.coding.instance");
  const cModel = useStringSetting("ai.coding.model");
  const cEffort = useStringSetting("ai.coding.effort");
  // "Same as assistant" is every coding setting empty; switching it off opens the controls before anything is written.
  const [choosing, setChoosing] = useState(false);
  const same = coding && !cInst && !cModel && !cEffort;
  const marked = keys.filter((k) => focus?.has(k));
  const open = !coding || !same || choosing || marked.length > 0;

  const a = pickProvider(data.items, inst);
  const p = coding ? pickProvider(data.items, cInst || inst) : a;
  const sameProvider = p?.id === a?.id;
  const shownModel = coding ? cModel || (sameProvider ? model : "") || p?.defaultModel : model || a?.defaultModel;
  const shownEffort = coding ? cEffort || (sameProvider ? effort : "") || p?.defaultEffort : effort || a?.defaultEffort;
  const id = coding ? cInst || inst : inst;
  const problem = !p ? (id ? `The picked provider (${id}) doesn't exist any more: pick another below.` : "No provider is on: turn one on, or add one.") : !p.enabled ? `${p.name} is off.` : p.available ? undefined : p.problem;

  const setSame = (on: boolean) => {
    if (!on) return setChoosing(true);
    setChoosing(false);
    for (const k of CODING) {
      const { def, r, at, here, value } = placeOf(k, scope);
      if (!def || !at || !value) continue;
      void (here ? resetSetting(k, at) : writeSetting(k, "", r, at));
    }
  };

  const menu = useContextMenu((): MenuEntry[] => [
    ...(coding
      ? ([
          { kind: "item", label: "Same as assistant", icon: Bot, checked: !open, onSelect: () => setSame(open) },
          { kind: "separator" },
        ] satisfies MenuEntry[])
      : []),
    ...keys.map((k, i): MenuEntry => {
      const { here } = placeOf(k, scope);
      return { kind: "item", label: `Reset ${LABELS[i]!.toLowerCase()}`, icon: RotateCcw, disabled: here ? false : "Not set here", onSelect: () => void resetSetting(k, placeOf(k, scope).at) };
    }),
    { kind: "separator" },
    ...keys.map((k, i): MenuEntry => ({ kind: "item", label: `Copy link to ${LABELS[i]!.toLowerCase()} (${k})`, icon: Link2, onSelect: () => void copy(location.origin + settingPath(k, scope), "link") })),
  ]);

  const Icon = coding ? Code2 : Bot;
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every action is also a control in the card
    <div onContextMenu={menu} className="rounded-md bg-surface-2 px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex h-6 items-center gap-2">
        <span className="flex items-center gap-1.5 text-2xs font-medium tracking-wide text-fg-subtle uppercase">
          <Icon size={11} aria-hidden /> {coding ? "Coding tasks" : "Assistant"}
        </span>
        <span className="flex-1" />
        {coding && (
          <label htmlFor="ai-coding-same" className="flex cursor-pointer items-center gap-2 text-xs text-fg-muted select-none">
            Same as assistant
            <Switch id="ai-coding-same" checked={!open} onCheckedChange={setSame} aria-label="Coding tasks use the assistant's provider, model and effort" />
          </label>
        )}
      </div>
      <AnimatePresence initial={false}>
        {open ? (
          <motion.div key="edit" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex flex-col gap-1 pt-1.5">
              {keys.map((k, i) => (
                <Field key={k} k={k} label={LABELS[i]!} scope={scope} marked={marked.includes(k)} />
              ))}
            </div>
          </motion.div>
        ) : (
          <motion.p
            key="same"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="flex items-center gap-2 overflow-hidden text-[13px] text-fg"
          >
            <span className="flex min-w-0 items-center gap-2 pt-1.5">
              {p && <InstanceLogo icon={p.icon} custom={p.customIcon} name={p.displayName} size={16} />}
              <span className="truncate">{p?.name ?? "Nothing"}</span>
              {shownModel && <span className="truncate font-mono text-2xs text-fg-muted">{shownModel}</span>}
              {shownEffort && <span className="shrink-0 rounded-full bg-tint/[0.06] px-1.5 text-2xs leading-4 text-fg-muted">{shownEffort}</span>}
              <span className="shrink-0 text-2xs text-fg-subtle">like the assistant</span>
            </span>
          </motion.p>
        )}
      </AnimatePresence>
      <AnimatePresence initial={false}>
        {problem && (
          <motion.div key="problem" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <span className="mt-1.5 flex items-center gap-2 text-2xs text-pretty text-danger">
              <span className="min-w-0 flex-1">{problem}</span>
              {data.canManage && p && !p.enabled && (
                <Button size="xs" variant="ghost" icon={Power} onClick={() => setProviderEnabled(qc, p, true)}>
                  Turn on
                </Button>
              )}
              {data.canManage && !p && (
                <Button size="xs" variant="ghost" icon={Plus} onClick={onAdd}>
                  Add
                </Button>
              )}
              {p?.enabled && (
                <Button size="xs" variant="ghost" icon={RotateCw} onClick={onFix}>
                  Check again
                </Button>
              )}
            </span>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

/** One setting edited in the card: label, control, and (fixed width, so nothing shifts) reset plus where its value comes from. */
function Field({ k, label, scope, marked }: { k: string; label: string; scope?: string; marked: boolean }) {
  const r = useResolvedSetting(k); // re-renders on change
  const d = useSettingDef(k); // and when the defs arrive
  const spring = useSpring("bouncy");
  const { def, at, here, value } = placeOf(k, scope, r, d);
  if (!def || !at) return null;
  const source = sourceOf(r);
  const locked = r?.locked;
  const id = `setting-${k}`;
  return (
    <div
      data-setting={k}
      tabIndex={-1}
      className={cn(
        "-mx-1.5 flex min-h-9 items-center gap-3 rounded-sm px-1.5 outline-none transition-[background-color,box-shadow] duration-300",
        marked && "bg-accent/[0.06] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent),transparent_65%)]",
      )}
    >
      <Tip content={`${def.description ?? def.title} (${k})`}>
        <label htmlFor={id} className="w-14 shrink-0 text-xs text-fg-muted">
          {label}
        </label>
      </Tip>
      <fieldset disabled={!!locked} className="flex min-w-0 flex-1 items-center">
        <AiWidget def={def} value={value} id={id} scope={scope} wide onChange={(v) => void writeSetting(k, v, resolvedSetting(k), at, !!def.dangerous)} />
      </fieldset>
      <span className="flex w-24 shrink-0 items-center justify-end gap-1">
        <AnimatePresence initial={false}>
          {here && !locked && (
            <motion.span initial={{ opacity: 0, scale: 0.6 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.6 }} transition={spring}>
              <Tip content={`Reset ${label.toLowerCase()}`}>
                <button
                  type="button"
                  aria-label={`Reset ${def.title}`}
                  onClick={() => void resetSetting(k, at)}
                  className="grid size-6 place-items-center rounded-full text-fg-subtle transition-[color,background-color,scale] duration-150 hover:bg-tint/[0.06] hover:text-fg active:scale-90"
                >
                  <RotateCcw size={12} />
                </button>
              </Tip>
            </motion.span>
          )}
        </AnimatePresence>
        <Tip content={locked ? `Locked: ${locked}` : `${sourceTip[source]}. Changes here apply ${at.scope === "instance" ? "to everyone on this instance" : at.scope === "user" ? "to you" : `to this ${at.scope}`}.`}>
          <span className={cn("rounded-full px-1.5 text-[10px] leading-4 font-medium transition-colors duration-200", sourceStyle[source])}>{locked ? "locked" : source}</span>
        </Tip>
      </span>
    </div>
  );
}
