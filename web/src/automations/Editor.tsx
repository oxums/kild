// New automation, or change one: the sentence on top with the same pickers as
// the rows, then its fields. "Try it" saves and runs it once, live, while the
// automation itself stays off. Before a new one is saved the sheet says in
// plain words what it may do.
import { CalendarClock, Play, Plus, ShieldCheck, Trash2, Webhook, Zap } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { SettingText } from "@/settings/SettingLink";
import { useOpenKey } from "@/traces/parts";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Sheet } from "@/ui/dialog";
import { Disclosure } from "@/ui/disclosure";
import { DropdownMenu } from "@/ui/dropdown";
import { Field, Input, Textarea } from "@/ui/input";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import type { Automation, AutomationOptions, AutomationRun } from "./api";
import { draftErrors, draftOf, inputOf, newDraft, newTrigger, patchOf, plain, whenSegs, why, type Draft } from "./logic";
import * as ops from "./ops";
import { Problems } from "./parts";
import { RepoFields, WhatFields } from "./pickers";
import { useOptions } from "./queries";
import { Sentence, unsavedPart, type PickCtx } from "./Sentence";

const LAST_REPO = "kild.coding.repository"; // the one New coding task remembers

interface Props {
  projectId: string;
  /** The one to change; undefined: a new one. */
  automation?: Automation;
  /** A starting point's id, for a new one. */
  start?: string;
  options: AutomationOptions;
  ctx: PickCtx;
  taken: readonly string[];
  /** Where a new one works unless someone chooses: where the person last was. */
  envId: string;
  onClose(): void;
  /** Saved; run: it was tried, and this is the run. */
  onSaved(a: Automation, run?: AutomationRun): void;
}

export function Editor(p: Props & { open: boolean }) {
  // Each opening starts fresh; the last one stays while the sheet slides out.
  const [used, setUsed] = useState(p.open);
  if (p.open && !used) setUsed(true);
  const key = useOpenKey(p.open);
  return used ? <Body key={key} {...p} /> : null;
}

function Body({ projectId, automation, start, options, ctx, taken, envId, onClose, onSaved, open }: Props & { open: boolean }) {
  const spring = useSpring("snappy");
  // The one the person saw when the sheet opened: its version goes along with the change.
  const [a, setA] = useState(automation);
  const [first] = useState(() => (automation ? draftOf(automation) : newDraft(options.starts.find((s) => s.id === start), options, envId, localStorage.getItem(LAST_REPO) ?? ctx.repos[0] ?? "", taken)));
  const [d, setDraft] = useState<Draft>(first);
  const [on, setOn] = useState(false);
  const [tried, setTried] = useState(false);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState<"save" | "try">();
  const here = useOptions(projectId, d.environmentId).data ?? options;
  const set = (p: Partial<Draft>) => (setDraft((x) => ({ ...x, ...p })), setError(""));
  const all = draftErrors(d, taken);
  const errors = tried ? all : {};
  const dirty = JSON.stringify(a ? patchOf(a, d) : inputOf(d)) !== JSON.stringify(a ? {} : inputOf(first));
  const missing = here.problems[0];

  const leave = async () => {
    if (dirty && !(await confirm({ title: a ? "Discard your changes?" : "Discard this automation?", body: "Nothing you wrote here is saved.", confirmLabel: "Discard", danger: true }))) return;
    onClose();
  };

  /** Saves what changed. A new one is off when it is only tried. */
  const save = async (how: "save" | "try") => {
    if (busy) return; // Enter does not know the buttons are off
    setTried(true);
    const bad = Object.values(all).find(Boolean);
    if (bad) return setError(bad);
    setBusy(how);
    setError("");
    try {
      const body = inputOf(d);
      const patch = a && patchOf(a, d);
      const saved = !a ? await ops.create(projectId, { ...body, enabled: how === "save" && on }) : Object.keys(patch!).length ? await ops.save(a, patch!, a.version) : a;
      localStorage.setItem(LAST_REPO, body.workspace.repository);
      setA(saved); // from here on it exists: pressing again changes it, never adds a second one
      if (how === "save") toast({ title: a ? `“${saved.name}” is saved` : `“${saved.name}” is ${saved.enabled ? "on" : "there, and off"}`, description: a || saved.enabled ? undefined : "Try it, then turn it on.", tone: "success" });
      onSaved(saved, how === "try" ? await ops.runNow(saved, false) : undefined);
    } catch (e) {
      setError(why(e));
    } finally {
      setBusy(undefined);
    }
  };

  const removeTrigger = async (i: number) => {
    const t = d.triggers[i]!;
    if (t.type === "incoming" && t.id && !(await confirm({ title: "Remove this address?", body: "Once you save, whoever calls it is refused. Its secret cannot be brought back.", confirmLabel: "Remove address", danger: true }))) return;
    set({ triggers: d.triggers.filter((x) => x.key !== t.key) });
  };

  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && !unsavedPart() && void leave()}
      className="w-[min(640px,calc(100vw-16px))]"
      title={a ? `Edit “${a.name}”` : "New automation"}
      description={a ? undefined : "Something happens, an agent works on it in a sandbox, and you get a pull request."}
      footer={
        // The footer grows upwards when it says an error: the buttons and what is above stay where they are.
        <div className="flex w-full flex-col gap-2.5">
          {error && (
            <p role="alert" className="k-rise max-h-40 overflow-y-auto text-xs text-pretty text-danger select-text">
              <SettingText text={error} />
            </p>
          )}
          <div className="flex items-center justify-end gap-2">
            <Button size="sm" variant="ghost" onClick={leave}>
              Cancel
            </Button>
            <Button size="sm" icon={Play} pending={busy === "try"} disabled={!!busy || !!missing} title={missing ? "Something is missing before it can run: see above" : "Saves it and runs it once, on the newest event that matches. The pull request is a real one."} onClick={() => save("try")}>
              Try it
            </Button>
            <Button size="sm" variant="primary" pending={busy === "save"} disabled={!!busy || (!!a && !dirty)} onClick={() => save("save")}>
              {a ? "Save" : on ? "Create and turn on" : "Create"}
            </Button>
          </div>
        </div>
      }
    >
      <form
        className="flex flex-col gap-5"
        onSubmit={(e) => {
          e.preventDefault();
          void save("save");
        }}
      >
        <div className="flex flex-col gap-2 empty:hidden">
          <Problems problems={here.problems} projectId={projectId} />
        </div>
        <p className="rounded-lg bg-surface-2 px-4 py-3 text-[15px] leading-7">
          <Sentence d={d} ctx={ctx} taken={taken} onSave={set} />.
        </p>

        <section className="flex flex-col gap-1.5" aria-label="What starts it">
          <h3 className="text-xs font-medium text-fg-muted">What starts it</h3>
          <ul className="flex flex-col gap-1.5">
            <AnimatePresence initial={false}>
              {d.triggers.map((t, i) => {
                const Icon = t.type === "event" ? Zap : t.type === "schedule" ? CalendarClock : Webhook;
                return (
                  <motion.li key={t.key} initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} transition={spring} className="overflow-hidden">
                    <div className="flex items-start gap-2.5 rounded-md bg-surface-2/60 py-1.5 pr-1.5 pl-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
                      <Icon size={13} aria-hidden className="mt-1.5 shrink-0 text-fg-subtle" />
                      <Sentence only={i} d={d} ctx={ctx} taken={taken} onSave={set} className="min-w-0 flex-1 py-0.5 leading-6" />
                      <IconButton label={`Remove: ${plain(whenSegs([t], ctx))}`} size="icon-sm" icon={Trash2} onClick={() => removeTrigger(i)} />
                    </div>
                  </motion.li>
                );
              })}
            </AnimatePresence>
          </ul>
          <div className="flex min-h-7 items-center gap-3">
            <DropdownMenu
              trigger={
                <Button size="xs" icon={Plus}>
                  {d.triggers.length ? "Add another" : "Add what starts it"}
                </Button>
              }
              entries={[
                { kind: "item", label: "An event of this project", icon: Zap, onSelect: () => set({ triggers: [...d.triggers, newTrigger("event")] }) },
                { kind: "item", label: "A schedule", icon: CalendarClock, onSelect: () => set({ triggers: [...d.triggers, newTrigger("schedule")] }) },
                { kind: "item", label: "An incoming request", icon: Webhook, onSelect: () => set({ triggers: [...d.triggers, newTrigger("incoming")] }) },
              ]}
            />
            <span role={errors.triggers ? "alert" : undefined} className={cn("text-2xs text-pretty", errors.triggers ? "text-danger" : "text-fg-subtle")}>
              {errors.triggers ?? (d.triggers.length > 1 ? "Any of them starts it." : "")}
            </span>
          </div>
        </section>

        <WhatFields d={d} errors={errors} onChange={set} />
        <RepoFields d={d} repos={ctx.repos} errors={errors} onChange={set} />
        <div className="grid grid-cols-2 gap-3">
          <Field label="Works in" hint="The environment its sandboxes belong to. You need to be able to edit it.">
            <Select aria-label="Works in" className="w-full" value={d.environmentId} onChange={(environmentId) => set({ environmentId })} items={ctx.envs.map((e) => ({ value: e.id, label: e.name }))} />
          </Field>
          <Field label="Budget per month" htmlFor="k-auto-budget" hint="US dollars, per calendar month (UTC). It stops when they are used up." error={errors.budget}>
            <Input id="k-auto-budget" type="number" min={0} step="any" inputMode="decimal" value={d.budget} onChange={(e) => set({ budget: e.target.value })} />
          </Field>
        </div>
        <Disclosure label="Advanced">
          <div className="flex flex-col gap-3 pt-1 pr-1 pb-1">
            <Field label="Sandbox image" htmlFor="k-auto-image" hint="Empty: the project's (coding.image).">
              <Input id="k-auto-image" mono value={d.image} placeholder={here.image} spellCheck={false} maxLength={500} onChange={(e) => set({ image: e.target.value })} />
            </Field>
            <Field label="Setup command" htmlFor="k-auto-setup" hint="Runs in the checkout before the agent starts. Empty: the project's (coding.setup).">
              <Textarea id="k-auto-setup" mono rows={2} value={d.setup} placeholder="bun install" spellCheck={false} maxLength={4000} onChange={(e) => set({ setup: e.target.value })} />
            </Field>
            <Field label="Source provider" htmlFor="k-auto-source" hint="Empty: the one that can open pull requests.">
              <Input id="k-auto-source" mono value={d.source} placeholder="g/github" spellCheck={false} onChange={(e) => set({ source: e.target.value })} />
            </Field>
          </div>
        </Disclosure>

        <MayDo protectedPaths={here.protected} />
        {!a && (
          <label htmlFor="k-auto-on" className="flex items-start justify-between gap-4 rounded-md bg-surface-2 px-3 py-2.5">
            <span className="flex min-w-0 flex-col gap-0.5">
              <span className="text-[13px] font-medium text-fg">Turn it on now</span>
              <span className="text-2xs text-pretty text-fg-subtle">{missing ? "Not yet: something it needs is missing, see above." : on ? "It starts by itself from now on." : "It stays off until you turn it on. Try it first."}</span>
            </span>
            <Switch id="k-auto-on" checked={on && !missing} disabled={!!missing} onCheckedChange={setOn} aria-label="Turn it on now" />
          </label>
        )}
        <button type="submit" hidden aria-label="Save" />
      </form>
    </Sheet>
  );
}

/** What it can and cannot do, before anyone saves it. */
function MayDo({ protectedPaths }: { protectedPaths: string[] }) {
  return (
    <div className="flex items-start gap-2.5 text-xs text-pretty text-fg-muted">
      <ShieldCheck size={14} aria-hidden className="mt-0.5 shrink-0 text-live" />
      <div className="flex flex-col gap-1">
        <p>
          It can do two things: read this repository in a sandbox, without your project's secrets, and open pull requests in it. It cannot merge, deploy or change settings.
        </p>
        <p>It runs as you, with your permissions at the time of each run.</p>
        {protectedPaths.length > 0 && (
          <p className="text-fg-subtle" title={protectedPaths.join("\n")}>
            <SettingText text="A change to files that run in CI or configure Kild waits for a person first (coding.protected_paths)." />
          </p>
        )}
      </div>
    </div>
  );
}
