// Duplicate an environment (Railway's "Duplicate environment", Render's
// blueprint copies): pick a name and how far to go — staged for review,
// applied, or deployed — then see what was not copied as-is.
import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowRight, Copy, PackageCheck, Rocket } from "lucide-react";
import { useRef, useState } from "react";
import { qk, useProjects } from "@/api/queries";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { toast } from "@/ui/toast";
import { envsApi, type DuplicateMode, type DuplicateResult } from "./api";
import { ErrorNote, NotesList } from "./parts";

const modeHint: Record<DuplicateMode, string> = {
  staged: "The copy lands in your draft of the new environment. Review it, then apply.",
  apply: "The copy is applied as the first revision. Nothing runs until you deploy.",
  deploy: "The copy is applied and every service in it starts building now.",
};

export function DuplicateDialog({ envId, open, onClose }: { envId: string; open: boolean; onClose: () => void }) {
  const { data } = useProjects();
  const env = data?.environments.find((e) => e.id === envId);
  const taken = new Set((data?.environments ?? []).filter((e) => e.projectId === env?.projectId).map((e) => e.name.toLowerCase()));
  const suggest = () => {
    const base = env ? `${env.name}-copy` : "copy";
    let n = base;
    for (let i = 2; taken.has(n.toLowerCase()); i++) n = `${base}-${i}`;
    return n;
  };
  const [name, setName] = useState(suggest);
  const [mode, setMode] = useState<DuplicateMode>("staged");
  const [error, setError] = useState<string | null>(null);
  const [result, setResult] = useState<DuplicateResult | null>(null);
  const input = useRef<HTMLInputElement>(null);
  const qc = useQueryClient();
  const navigate = useNavigate();
  const clash = taken.has(name.trim().toLowerCase()) ? `“${name.trim()}” is taken in this project. Pick another name.` : null;

  const run = async () => {
    if (!name.trim() || clash) return input.current?.focus();
    setError(null);
    try {
      const r = await envsApi.duplicate(envId, name.trim(), mode);
      setResult(r);
      await qc.invalidateQueries({ queryKey: qk.projects });
      if (!r.notes.length) openNew(r);
    } catch (e) {
      setError(errorText(e));
    }
  };

  const openNew = (r: DuplicateResult) => {
    onClose();
    if (!env) return;
    void navigate({ to: "/p/$projectId/e/$envId", params: { projectId: env.projectId, envId: r.environment.id } });
    toast({
      title: `Created “${r.environment.name}”`,
      description: mode === "staged" ? "The copy is staged. Open Review to apply it." : mode === "deploy" ? `${r.deployments.length} services are building.` : `Applied as revision ${r.revision}.`,
      tone: "success",
    });
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={result ? `Copied to “${result.environment.name}”` : `Duplicate “${env?.name ?? "environment"}”`}
      description={result ? "A few things were not copied as-is. Set them in the new environment." : "Services, settings, variables and wiring are copied. Data, sealed values and custom domains are not."}
      initialFocus={input}
      footer={
        result ? (
          <Button variant="primary" iconRight={ArrowRight} onClick={() => openNew(result)}>
            Open {result.environment.name}
          </Button>
        ) : (
          <>
            <Button variant="ghost" onClick={onClose}>
              Cancel
            </Button>
            <Button variant="primary" icon={mode === "deploy" ? Rocket : Copy} disabled={!!clash || !name.trim()} onClick={run}>
              {mode === "deploy" ? "Duplicate and deploy" : "Duplicate"}
            </Button>
          </>
        )
      }
    >
      {result ? (
        <NotesList notes={result.notes} />
      ) : (
        <form
          className="flex flex-col gap-2"
          onSubmit={(e) => {
            e.preventDefault();
            void run();
          }}
        >
          <Field label="Name" htmlFor="dup-name" error={clash}>
            <Input id="dup-name" ref={input} value={name} maxLength={63} spellCheck={false} autoComplete="off" onFocus={(e) => e.currentTarget.select()} onChange={(e) => setName(e.target.value)} aria-invalid={!!clash || undefined} />
          </Field>
          <Field label="Then">
            <Segmented
              aria-label="After copying"
              value={mode}
              onChange={setMode}
              items={[
                { value: "staged", label: "Stage for review", icon: PackageCheck },
                { value: "apply", label: "Apply", icon: Copy },
                { value: "deploy", label: "Deploy", icon: Rocket },
              ]}
            />
          </Field>
          {/* Fixed height: the three hints differ in length and must not move the footer. */}
          <p className="-mt-3 min-h-[2lh] text-pretty text-fg-muted">{modeHint[mode]}</p>
          <ErrorNote text={error} />
        </form>
      )}
    </Dialog>
  );
}
