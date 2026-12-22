// The Function form of the Add picker: name, runner (with whether its runtime
// is installed and the command that installs it), the language for f/source,
// the image for f/oci, for f/wasm the language Kild compiles (D363) or the
// component (a starter, an uploaded .wasm or a registry reference), and public or not. Adding creates the function from
// a starter and deploys it at once (it is a revision of its own, not staged);
// with an upload it is created first and the upload deploys it.
import { useEffect } from "react";
import { Reveal } from "@/forms/widgets/common";
import { bytes } from "@/lib/format";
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
import { functionsApi, type FunctionRunnerView } from "./api";
import { fileProblem, startUpload } from "./artifact";
import { ComponentDrop } from "./ArtifactCard";
import { LanguagePicker } from "./LanguagePicker";
import { putFunction, useRunners } from "./queries";
import { LanguageRows } from "./Toolchain";

type Code = "code" | "starter" | "upload" | "oci";
const components: { value: Code; label: string }[] = [
  { value: "starter", label: "Starter" },
  { value: "upload", label: "Upload" },
  { value: "oci", label: "Registry" },
];
/** Where the runner compiles source too (D363), the example in a language takes the place of the ready-made component. */
const codes: typeof components = [{ value: "code", label: "Write it here" }, { value: "upload", label: "Upload a component" }, { value: "oci", label: "Registry" }];
/** The language picked before if this runner has it too. */
const languageOf = (r: FunctionRunnerView, was?: string) => [was, "javascript"].find((p) => p && r.presets?.includes(p)) ?? r.presets?.[0];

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
    const writes = r.artifacts && !!r.presets?.length && (!fn?.component || fn.component === "starter");
    set({
      fn: {
        runner: r.id,
        label: r.name,
        preset: process && !isOci ? (r.presets?.find((p) => p === fn?.preset) ?? r.presets?.[0] ?? "node") : writes ? languageOf(r, fn?.preset) : undefined,
        public: fn?.public ?? false,
        needsImage: isOci,
        component: r.artifacts && !writes ? (fn?.component ?? "starter") : undefined,
        file: fn?.file,
        fileError: fn?.fileError,
        ref: fn?.ref,
        ...patch,
      },
    });
  };

  const writable = !!picked?.presets?.length;
  const max = picked?.maxArtifactBytes;
  const pickFile = async (file: File) => fn && set({ fn: { ...fn, file, fileError: await fileProblem(file, max) } });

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
              ? "No function runner is set up. Add f/deno for JavaScript and TypeScript, f/wasm for WebAssembly or f/source to build containers in Settings › Components."
              : picked && !picked.available
                ? picked.unavailableReason
                : picked?.artifacts && picked.presets?.length
                  ? "Runs WebAssembly: starts in milliseconds. Kild compiles your code, or takes a component you built."
                  : picked?.artifacts
                  ? "Runs one compiled WebAssembly component (.wasm) from any language that builds for WASI HTTP: starts in milliseconds."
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
            description: `${r.component} · ${r.artifacts ? "WebAssembly" : r.tier === "isolate" ? "isolate" : "container"}`,
            badge: !r.available ? "not installed" : r.isDefault ? "default" : undefined,
            badgeTone: !r.available ? ("warn" as const) : ("neutral" as const),
          }))}
        />
      </Field>
      {fn?.preset && !picked?.artifacts && (
        <Field label="Language">
          <LanguagePicker value={fn.preset} onChange={(preset) => set({ fn: { ...fn, preset } })} offered={picked?.presets} />
        </Field>
      )}
      {fn && picked?.artifacts && (
        // The padding is room for the focus ring and the drop box's bounce, which Reveal would cut off.
        <div className="-mx-1 flex flex-col">
          <Field label={writable ? "Code" : "Component"} className="px-1" hint={!fn.component ? "It starts from a small example that you change in the Code tab." : fn.component === "starter" ? "A ready-made one that answers JSON; replace it later in the Code tab." : fn.component === "upload" ? "It is sent once the function is created, then deployed." : "Pulled at every deploy: a tag is read again each time, a digest (@sha256:…) pins it."}>
            <Segmented size="sm" className="self-start" aria-label={writable ? "Code" : "Component"} value={fn.component ?? "code"} onChange={(c) => set({ fn: { ...fn, component: c === "code" ? undefined : c, preset: c === "code" ? languageOf(picked, fn.preset) : undefined } })} items={writable ? codes : components} />
          </Field>
          <Reveal show={!fn.component}>
            <div className="px-1 pt-2">
              <LanguageRows languages={picked.presets ?? []} value={fn.preset ?? ""} onChange={(preset) => set({ fn: { ...fn, preset } })} />
            </div>
          </Reveal>
          <Reveal show={fn.component === "upload"}>
            <Field className="px-1 pt-2" error={fn.fileError}>
              <ComponentDrop
                picked={!!fn.file && !fn.fileError}
                title={fn.file ? fn.file.name : "Choose a .wasm file, or drop one here"}
                hint={fn.file ? `${bytes(fn.file.size, 1)} · click to pick another` : `A component, e.g. built for wasm32-wasip2${max ? ` · up to ${bytes(max)}` : ""}`}
                onFile={(f) => void pickFile(f)}
              />
            </Field>
          </Reveal>
          <Reveal show={fn.component === "oci"}>
            <Field label="Reference" htmlFor="k-add-fn-ref" className="px-1 pt-2 pb-1">
              <Input id="k-add-fn-ref" mono spellCheck={false} autoComplete="off" value={fn.ref ?? ""} placeholder="ghcr.io/acme/hello:1.0" onChange={(e) => set({ fn: { ...fn, ref: e.target.value } })} />
            </Field>
          </Reveal>
        </div>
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
      preset: f.preset as Parameters<typeof functionsApi.create>[1]["preset"],
      image: f.needsImage ? d.image.trim() : undefined,
      public: f.public,
      source: f.component === "oci" ? { kind: "oci", ref: f.ref!.trim() } : undefined,
      deploy: f.component === "upload" ? false : undefined, // the upload deploys it
      position: place([item])[item.name],
    });
    void queryClient.invalidateQueries({ queryKey: qk.env(envId) });
    for (const w of res.warnings ?? []) toast({ title: "Created with a warning", description: w, tone: "info" });
    if (f.component === "upload") {
      putFunction(res.function);
      void startUpload(res.function, f.file!); // the form checked the file; it goes on after the form closes
    }
    return res.function.id;
  } catch (e) {
    toast({ title: "Couldn't create the function", description: errorText(e), tone: "danger" });
    throw e;
  }
}
