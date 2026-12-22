// A function runner that refused a deployment because its runtime program is
// missing ("deno was not found …", "f-wasm, the program that runs WebAssembly
// functions, was not found …"): one button installs it with the
// component's own runnable recipe (D114, as Kild's user) and restarts the
// runner, showing each step. Only shown when a recipe can run without root;
// when the program is there already it offers the reload alone.
import { useQuery } from "@tanstack/react-query";
import { Download } from "lucide-react";
import { useState } from "react";
import { api } from "@/api/api";
import { errorText } from "@/panel/ops";
import { endText, shownRecipe, type RequirementStatus } from "@/components/requirements";
import { requirementsApi } from "@/components/requirements-api";
import { Button } from "@/ui/button";
import { SpinnerFill } from "@/ui/spinners";
import { toast } from "@/ui/toast";

/** The runner instance and its component kind, from a "… was not found … Settings → Components → f/deno" failure. Not where a path someone set is wrong ("the runner binary …"): an install would not be used. */
export function runnerFixOf(message: string | undefined): { instance: string; kind: string } | null {
  const m = /The runner (\S+) refused the function: (?!.*the runner binary )[^(]*? was not found[\s\S]*Settings → Components → ([a-z]+\/[\w-]+)/.exec(message ?? "");
  return m ? { instance: m[1]!, kind: m[2]! } : null;
}

/** The missing requirements Kild can install itself, each with the recipe to run. */
export function installable(list: readonly RequirementStatus[] | null | undefined) {
  return (list ?? []).flatMap((st) => {
    // The host's preferred recipe when Kild may run it, else any other it may (npm missing: the release binary).
    const shown = shownRecipe(st);
    const r = shown?.runnable ? shown : st.recipes?.find((x) => x.runnable);
    return !st.met && r ? [{ st, recipe: r }] : [];
  });
}

export function RunnerFix({ instance, kind }: { instance: string; kind: string }) {
  const [step, setStep] = useState<string | null>(null);
  const report = useQuery({ queryKey: ["requirements", kind], queryFn: () => requirementsApi.check(kind, true), staleTime: 10_000 });
  const todo = installable(report.data?.requirements);
  const missing = (report.data?.requirements ?? []).filter((st) => !st.met && !st.optional).length;
  // Everything found: the runner still remembers the old miss, so a reload is the fix.
  if (!step && report.data === undefined) return null;
  // Nothing Kild may run (root needed, no package manager…): the button stays, disabled, saying why.
  const blocked =
    missing > 0 && !todo.length
      ? ((report.data?.requirements ?? []).flatMap((st) => (st.met ? [] : [shownRecipe(st)?.notRunnable])).find(Boolean) ?? "Kild can't install this itself: run the command above on the server.")
      : undefined;

  const run = async () => {
    try {
      for (const { st, recipe } of todo) {
        setStep(`Installing ${st.name}`);
        let out = "";
        const end = await requirementsApi.install({ component: kind, requirement: st.name, recipe: recipe.id }, (l) => {
          out = (out + ("stdout" in l ? l.stdout : "stderr" in l ? l.stderr : "")).slice(-600);
        });
        const r = endText(end, st.name);
        // The toast has no output pane above it: quote the end of the output instead.
        if (!r.ok) throw new Error(`${r.text.replace("Its output above says why; fix", "Fix")}${out.trim() ? ` Last output: ${out.trim().split("\n").slice(-4).join(" · ")}` : ""}`);
      }
      setStep("Reloading component");
      await api.controlComponent(instance, "restart");
      toast({ tone: "success", title: `Installed and reloaded ${kind}`, description: "Redeploy to run the function on it." });
      await report.refetch();
    } catch (e) {
      toast({ tone: "danger", title: `Couldn't install for ${kind}`, description: errorText(e) });
    } finally {
      setStep(null);
    }
  };

  return (
    <div className="col-span-2 flex items-center gap-2.5">
      <Button size="xs" variant="primary" icon={step ? undefined : Download} disabled={!!step || !!blocked} aria-busy={!!step || undefined} onClick={() => void run()} className="shrink-0">
        {step ? (
          <>
            <SpinnerFill size={12} />
            {step}…
          </>
        ) : todo.length || blocked ? (
          "Install and reload component"
        ) : (
          "Reload component"
        )}
      </Button>
      {blocked && <span className="min-w-0 text-2xs text-pretty text-fg-subtle">{blocked}</span>}
    </div>
  );
}
