// Sync from another environment (Railway's "Sync environments"): compare,
// pick what to bring over, and stage it into your draft here, where Review
// shows it like any other edit. Resources pair up by name; this environment
// keeps its own sealed values, domains, branches and data.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowDownToLine, GitCompareArrows } from "lucide-react";
import { useState } from "react";
import { qk, useProjects } from "@/api/queries";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { Dialog } from "@/ui/dialog";
import { Field } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { envsApi } from "./api";
import { Checkbox, DiffRow, ErrorNote, NotesList } from "./parts";
import { openReview } from "./review";

export function SyncDialog({ envId, from: initialFrom, open, onClose }: { envId: string; from?: string; open: boolean; onClose: () => void }) {
  const { data } = useProjects();
  const env = data?.environments.find((e) => e.id === envId);
  const others = (data?.environments ?? []).filter((e) => e.projectId === env?.projectId && e.id !== envId);
  const [from, setFrom] = useState(initialFrom ?? others[0]?.id ?? "");
  // Unpicked, by id: new differences start picked, removals start unpicked (the safe default).
  const [off, setOff] = useState<Set<string> | null>(null);
  const [shared, setShared] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const qc = useQueryClient();
  const preview = useQuery({ queryKey: ["env-sync", envId, from], queryFn: () => envsApi.syncPreview(envId, from), enabled: open && !!from, staleTime: 0, meta: { asks: true } });
  const diff = preview.data?.diff;
  const rows = diff?.resources ?? [];
  const unpicked = off ?? new Set(rows.filter((r) => r.change === "removed").map((r) => r.id));
  const picked = rows.filter((r) => !unpicked.has(r.id));
  const sharedFields = diff?.fields?.length ?? 0;
  const nothing = !!preview.data && rows.length === 0 && sharedFields === 0;
  const fromName = others.find((e) => e.id === from)?.name ?? "the other environment";
  const toggle = (id: string, on: boolean) => {
    const next = new Set(unpicked);
    if (on) next.delete(id);
    else next.add(id);
    setOff(next);
  };

  const run = async () => {
    if (!env || (!picked.length && !(shared && sharedFields))) return;
    setError(null);
    const removing = picked.filter((r) => r.change === "removed").map((r) => `“${r.name}”`);
    let confirmName: string | undefined;
    if (removing.length || env.protected) {
      const ok = await confirm({
        title: removing.length ? `Remove ${removing.join(", ")} from ${env.name}?` : `Stage changes into protected “${env.name}”?`,
        body: removing.length
          ? `${removing.length === 1 ? "It is" : "They are"} not in ${fromName}. Applying the draft stops ${removing.length === 1 ? "it" : "them"} and deletes ${removing.length === 1 ? "its" : "their"} data for good.`
          : "The changes go into your draft. Applying them still needs the environment's approval rules.",
        confirmLabel: "Stage sync",
        danger: removing.length > 0,
        typeToConfirm: env.name,
      });
      if (!ok) return;
      confirmName = env.name;
    }
    try {
      // Always the ids picked: an empty list means none (shared variables only), and a fresh
      // difference that appeared since the comparison is never staged unseen.
      await envsApi.sync(envId, { from, resources: picked.map((r) => r.id), shared: shared && sharedFields > 0, confirm: confirmName });
      await qc.invalidateQueries({ queryKey: qk.env(envId) });
      onClose();
      toast({ title: `Staged ${picked.length} ${picked.length === 1 ? "difference" : "differences"} from ${fromName}`, description: "Review and apply them when you're ready.", tone: "success", action: { label: "Review", onClick: () => openReview(envId) } });
    } catch (e) {
      setError(errorText(e));
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title={`Sync into “${env?.name ?? "environment"}”`}
      description="Brings services, settings, variables and wiring over from another environment. This one keeps its own sealed values, domains, branches and data."
      footer={
        <>
          <span className="mr-auto text-xs text-fg-subtle tabular-nums">{rows.length > 0 && `${picked.length} of ${rows.length} picked`}</span>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" icon={ArrowDownToLine} disabled={!preview.data || nothing || (!picked.length && !(shared && sharedFields))} onClick={run}>
            Stage sync
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        <Field label="From" className="max-w-xs">
          <Select
            value={from}
            onChange={(v: string) => {
              setFrom(v);
              setOff(null);
              setError(null);
            }}
            placeholder={others.length ? "Pick an environment" : "No other environment"}
            items={others.map((e) => ({ value: e.id, label: e.name }))}
          />
        </Field>
        {/* A fixed minimum keeps the dialog from jumping while the comparison loads. */}
        <div className="-mt-2 min-h-40">
          {preview.isPending && from ? (
            <div className="flex flex-col gap-1.5" aria-busy>
              {[0, 1, 2].map((i) => (
                <Skeleton key={i} className="h-9 w-full" />
              ))}
            </div>
          ) : preview.error ? (
            <ErrorNote text={errorText(preview.error)} />
          ) : nothing ? (
            <div className="flex h-40 flex-col items-center justify-center gap-2 text-fg-muted">
              <GitCompareArrows size={20} className="text-fg-subtle" />
              <p>
                {env?.name} already matches {fromName}.
              </p>
            </div>
          ) : (
            <div className="flex flex-col gap-3">
              {rows.length > 0 && (
                <fieldset className="flex flex-col gap-0.5" aria-label="Differences to bring over">
                  {rows.map((d) => (
                    <DiffRow key={d.id} d={d} checked={!unpicked.has(d.id)} onChange={(v) => toggle(d.id, v)} />
                  ))}
                </fieldset>
              )}
              {sharedFields > 0 && (
                <label className="flex h-9 cursor-default items-center gap-2.5 rounded-sm px-2 text-[13px] hover:bg-surface-2">
                  <Checkbox checked={shared} onChange={setShared} label="Include shared variables" />
                  <span className={shared ? "text-fg" : "text-fg-subtle"}>Shared variables</span>
                  <span className="text-2xs text-fg-subtle">
                    {sharedFields} {sharedFields === 1 ? "difference" : "differences"}
                  </span>
                </label>
              )}
              {(preview.data?.notes.length ?? 0) > 0 && (
                <div className="flex flex-col gap-1.5">
                  <h3 className="text-xs font-medium text-fg-muted">Not brought over as-is</h3>
                  <NotesList notes={preview.data!.notes} />
                </div>
              )}
            </div>
          )}
        </div>
        <ErrorNote text={error} />
      </div>
    </Dialog>
  );
}
