// Environment protection, after GitHub's protected environments (required
// reviewers, who may deploy) and Railway's restricted environments: who may
// change a protected environment, and whether changes need an approval.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ShieldCheck, ShieldOff } from "lucide-react";
import { useState } from "react";
import { qk } from "@/api/queries";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Dialog } from "@/ui/dialog";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { cn } from "@/lib/cn";
import { envFullKey, envsApi, type EnvironmentFull } from "./api";
import { Checkbox, ErrorNote } from "./parts";

const ROLES = [
  { id: "editor", label: "Editors", hint: "change services, settings and variables" },
  { id: "deployer", label: "Deployers", hint: "deploy and roll back" },
];

export function ProtectionDialog({ envId, open, onClose }: { envId: string; open: boolean; onClose: () => void }) {
  const q = useQuery({ queryKey: envFullKey(envId), queryFn: () => envsApi.environment(envId), enabled: open });
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={`Protect “${q.data?.name ?? "environment"}”`}
      description="Owners can always change a protected environment. Pick who else can, and whether their changes wait for an approval."
    >
      {q.data ? <Form key={q.data.id} env={q.data} onClose={onClose} /> : q.error ? <ErrorNote text={errorText(q.error)} /> : <Skeleton className="h-48 w-full" />}
    </Dialog>
  );
}

function Form({ env, onClose }: { env: EnvironmentFull; onClose: () => void }) {
  const [on, setOn] = useState(env.protected);
  const [roles, setRoles] = useState(new Set(env.protection?.roles ?? []));
  const [approval, setApproval] = useState(!!env.protection?.requireApproval);
  const [error, setError] = useState<string | null>(null);
  const qc = useQueryClient();
  const users = env.protection?.users ?? [];

  const save = async () => {
    if (env.protected && !on) {
      const ok = await confirm({
        title: `Stop protecting “${env.name}”?`,
        body: "Everyone with edit rights on the project can then change and deploy it without an approval.",
        confirmLabel: "Stop protecting",
        danger: true,
      });
      if (!ok) return;
    }
    setError(null);
    try {
      const out = await envsApi.update(env.id, { protected: on, protection: { roles: [...roles], users, requireApproval: approval } });
      qc.setQueryData(envFullKey(env.id), out);
      await qc.invalidateQueries({ queryKey: qk.projects });
      onClose();
      toast({ title: on ? `“${env.name}” is protected` : `“${env.name}” is no longer protected`, tone: "success" });
    } catch (e) {
      setError(errorText(e));
    }
  };

  return (
    <div className="flex flex-col gap-3">
      <label htmlFor="env-protected" className="flex items-center gap-3 rounded-md bg-surface-2/60 px-3 py-2.5">
        {on ? <ShieldCheck size={16} className="text-live" aria-hidden /> : <ShieldOff size={16} className="text-fg-subtle" aria-hidden />}
        <div className="min-w-0 flex-1">
          <div className="text-fg">Protected</div>
          <div className="text-xs text-fg-muted">Only owners and the people below can change it.</div>
        </div>
        <Switch id="env-protected" checked={on} onCheckedChange={setOn} aria-label="Protected" />
      </label>
      {/* Stays mounted, dimmed when off, so turning protection on doesn't push the footer down. */}
      <fieldset disabled={!on} className={cn("flex flex-col gap-0.5 transition-opacity duration-200", !on && "opacity-40")} aria-label="Who else can change it">
        <legend className="mb-1 text-xs font-medium text-fg-muted">Who else can change it</legend>
        {ROLES.map((r) => (
          <label key={r.id} className="flex h-9 cursor-default items-center gap-2.5 rounded-sm px-2 hover:bg-surface-2">
            <Checkbox
              checked={roles.has(r.id)}
              disabled={!on}
              label={r.label}
              onChange={(v) => {
                const next = new Set(roles);
                if (v) next.add(r.id);
                else next.delete(r.id);
                setRoles(next);
              }}
            />
            <span className="text-fg">{r.label}</span>
            <span className="truncate text-xs text-fg-subtle">{r.hint}</span>
          </label>
        ))}
        {users.length > 0 && (
          <p className="px-2 text-xs text-fg-subtle">
            Plus {users.length} {users.length === 1 ? "person" : "people"} by name (PATCH /v1/environments/{"{id}"} protection.users).
          </p>
        )}
        <label htmlFor="env-approval" className="mt-2 flex items-center gap-3 rounded-md px-2 py-1.5 hover:bg-surface-2">
          <div className="min-w-0 flex-1">
            <div className="text-fg">Require approval</div>
            <div className="text-xs text-pretty text-fg-muted">Everyone but owners and admins stages changes and asks for approval. Nobody can approve their own request.</div>
          </div>
          <Switch id="env-approval" checked={approval} onCheckedChange={setApproval} disabled={!on} aria-label="Require approval" />
        </label>
      </fieldset>
      <ErrorNote text={error} />
      <div className="-mx-5 -mb-4 flex justify-end gap-2 border-t border-line bg-canvas/60 px-5 py-3">
        <Button variant="ghost" onClick={onClose}>
          Cancel
        </Button>
        <Button variant="primary" onClick={save}>
          Save
        </Button>
      </div>
    </div>
  );
}
