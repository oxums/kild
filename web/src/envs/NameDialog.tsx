// New environment (empty) or rename one.
import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { useRef, useState } from "react";
import { qk, useProjects } from "@/api/queries";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { envsApi } from "./api";
import { ErrorNote } from "./parts";

export function NameDialog({ projectId, envId, open, onClose }: { projectId: string; envId?: string; open: boolean; onClose: () => void }) {
  const { data } = useProjects();
  const envs = (data?.environments ?? []).filter((e) => e.projectId === projectId);
  const env = envs.find((e) => e.id === envId);
  const [name, setName] = useState(env?.name ?? "");
  const [error, setError] = useState<string | null>(null);
  const input = useRef<HTMLInputElement>(null);
  const qc = useQueryClient();
  const navigate = useNavigate();
  const trimmed = name.trim();
  const clash = envs.some((e) => e.id !== envId && e.name.toLowerCase() === trimmed.toLowerCase()) ? `“${trimmed}” is taken in this project. Pick another name.` : null;

  const save = async () => {
    if (!trimmed || clash) return input.current?.focus();
    if (env && trimmed === env.name) return onClose();
    setError(null);
    try {
      const out = env ? await envsApi.update(env.id, { name: trimmed }) : await envsApi.create(projectId, trimmed);
      await qc.invalidateQueries({ queryKey: qk.projects });
      onClose();
      if (!env) void navigate({ to: "/p/$projectId/e/$envId", params: { projectId, envId: out.id } });
    } catch (e) {
      setError(errorText(e));
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="sm"
      title={env ? `Rename “${env.name}”` : "New environment"}
      description={env ? "Generated domains keep their current names." : "An empty environment. To start from an existing one, use Duplicate instead."}
      initialFocus={input}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" disabled={!trimmed || !!clash} onClick={save}>
            {env ? "Rename" : "Create"}
          </Button>
        </>
      }
    >
      <form
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        <Field label="Name" htmlFor="env-name" error={clash}>
          <Input id="env-name" ref={input} value={name} maxLength={63} spellCheck={false} autoComplete="off" placeholder="staging" onFocus={(e) => e.currentTarget.select()} onChange={(e) => setName(e.target.value)} aria-invalid={!!clash || undefined} />
        </Field>
        <ErrorNote text={error} />
      </form>
    </Dialog>
  );
}
