// The Function form of the Add picker: name, runner (with whether its runtime
// is installed and the command that installs it), the language for f/source,
// the image for f/oci, and public or not. Adding creates the function from a
// starter and deploys it at once (it is a revision of its own, not staged).
import { useEffect } from "react";
import type { Draft, StageItem } from "@/canvas/add/plan";
import { place } from "@/canvas/add/stage";
import { queryClient } from "@/app/queryClient";
import { qk } from "@/api/queries";
import { errorText } from "@/panel/ops";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { functionsApi } from "./api";
import { useRunners } from "./queries";

const presets = [
  { value: "node", label: "Node" },
  { value: "bun", label: "Bun" },
  { value: "python", label: "Python" },
];

export function AddFunctionForm({ draft, set }: { draft: Draft; set(p: Partial<Draft>): void }) {
  const { data: runners, isPending, error } = useRunners();
  const usable = (runners ?? []).filter((r) => r.enabled);
  const fn = draft.fn;
  const picked = usable.find((r) => r.id === fn?.runner);

  const pick = (id: string, patch: Partial<NonNullable<Draft["fn"]>> = {}) => {
    const r = usable.find((x) => x.id === id);
    if (!r) return;
    const process = r.tier === "process";
    const isOci = r.component === "f/oci";
    set({
      fn: {
        runner: r.id,
        label: r.name,
        preset: process && !isOci ? (fn?.preset ?? r.presets?.[0] ?? "node") : undefined,
        public: fn?.public ?? false,
        needsImage: isOci,
        ...patch,
      },
    });
  };

  // The default runner (or the only one) is picked as soon as the list arrives.
  const first = usable.find((r) => r.isDefault)?.id ?? usable.find((r) => r.available)?.id ?? usable[0]?.id;
  useEffect(() => {
    if (!fn?.runner && first) pick(first);
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once the runners load
  }, [first]);

  return (
    <div className="flex flex-col gap-3 pb-2">
      <Field label="Name" htmlFor="k-add-fn-name">
        <Input id="k-add-fn-name" data-back="" value={draft.name} placeholder="function" onChange={(e) => set({ name: e.target.value })} />
      </Field>
      <Field
        label="Runner"
        hint={
          error
            ? `Couldn't list the runners: ${errorText(error)}`
            : !isPending && !usable.length
              ? "No function runner is set up. Add f/deno (or f/source to build containers) in Settings › Components."
              : picked && !picked.available
                ? picked.unavailableReason
                : picked?.tier === "isolate"
                  ? "Runs TypeScript or JavaScript in its own runtime: starts in milliseconds, no build."
                  : picked
                    ? "Builds a container from your code (or runs your image) and wakes it on demand."
                    : undefined
        }
      >
        <Select
          aria-label="Runner"
          value={fn?.runner}
          onChange={(id) => pick(id)}
          placeholder={isPending ? "Loading runners…" : "No runners"}
          items={usable.map((r) => ({
            value: r.id,
            label: r.name,
            description: `${r.component} · ${r.tier === "isolate" ? "isolate" : "container"}`,
            badge: !r.available ? "not installed" : r.isDefault ? "default" : undefined,
            badgeTone: !r.available ? ("warn" as const) : ("neutral" as const),
          }))}
        />
      </Field>
      {fn?.preset && (
        <Field label="Language">
          <Segmented size="sm" aria-label="Language" value={fn.preset} onChange={(v) => fn && set({ fn: { ...fn, preset: v } })} items={presets.filter((p) => !picked?.presets?.length || picked.presets.includes(p.value))} />
        </Field>
      )}
      {fn?.needsImage && (
        <Field label="Image" htmlFor="k-add-fn-image" hint="It serves HTTP on $PORT (8080). Kild calls it for every trigger.">
          <Input id="k-add-fn-image" mono value={draft.image} placeholder="ghcr.io/you/hello:1" onChange={(e) => set({ image: e.target.value })} />
        </Field>
      )}
      <label htmlFor="k-add-fn-public" className="flex items-center gap-3 text-xs text-fg">
        <Switch id="k-add-fn-public" checked={!!fn?.public} disabled={!fn} onCheckedChange={(v) => fn && set({ fn: { ...fn, public: v } })} aria-label="Public" />
        <span className="flex-1">
          Anyone can call it
          <span className="block text-2xs text-fg-subtle">Off: only signed-in members and API tokens.</span>
        </span>
      </label>
    </div>
  );
}

/** Creates and deploys the function the form describes; returns its id. Errors are shown, then rethrown so the picker stays open. */
export async function createFunction(envId: string, d: Draft, item: StageItem): Promise<string> {
  const f = d.fn!;
  try {
    const res = await functionsApi.create(envId, {
      name: item.name,
      runner: f.runner,
      preset: (f.preset as "node" | "bun" | "python" | undefined) ?? undefined,
      image: f.needsImage ? d.image.trim() : undefined,
      public: f.public,
      position: place([item])[item.name],
    });
    void queryClient.invalidateQueries({ queryKey: qk.env(envId) });
    for (const w of res.warnings ?? []) toast({ title: "Created with a warning", description: w, tone: "info" });
    return res.function.id;
  } catch (e) {
    toast({ title: "Couldn't create the function", description: errorText(e), tone: "danger" });
    throw e;
  }
}
