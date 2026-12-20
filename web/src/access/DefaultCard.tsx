// The project's default access policy ("every PR preview needs a Kild
// login"): a one-line summary, Edit in a dialog with the same editor and a
// "Previews only" switch, Remove with confirmation. Services that set no
// policy of their own follow it (the tab shows an inherited badge).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Layers, Pencil, Trash2 } from "lucide-react";
import { useState } from "react";
import { ErrorNote } from "@/envs/parts";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Segmented } from "@/ui/segmented";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { accessApi, accessKey, type AccessPolicy, type AccessView, type ProjectDflt } from "./api";
import { policyErrors, PUBLIC, summary } from "./logic";
import { PolicyEditor } from "./PolicyEditor";

export function DefaultCard({ projectId, view, defaultSession, readOnly }: { projectId: string; view: AccessView; defaultSession: number; readOnly?: string | false }) {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: accessKey.default(projectId), queryFn: () => accessApi.getDefault(projectId), initialData: view.default, staleTime: 10_000 });
  const d = q.data;
  const has = !!d?.policy?.protected;
  const [editing, setEditing] = useState(false);
  const refresh = () => void qc.invalidateQueries({ queryKey: accessKey.all });
  const remove = async () => {
    if (!(await confirm({ title: "Remove the project default?", body: "Services without a policy of their own become public at once.", confirmLabel: "Remove", danger: true }))) return;
    try {
      qc.setQueryData(accessKey.default(projectId), await accessApi.removeDefault(projectId));
      refresh();
      toast({ tone: "success", title: "Project default removed" });
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't remove the project default", description: errorText(e) });
    }
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: has ? "Edit default…" : "Set a default…", icon: Pencil, disabled: readOnly || false, onSelect: () => setEditing(true) },
    { kind: "item", label: "Remove default…", icon: Trash2, danger: true, disabled: readOnly || (has ? false : "There is no default"), onSelect: () => void remove() },
  ]);

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: Edit and Remove are buttons
    <section aria-labelledby="default-h" onContextMenu={menu} className="flex items-center gap-3 rounded-[12px] bg-surface-2 px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <Layers size={15} className="shrink-0 text-fg-subtle" aria-hidden />
      <div className="min-w-0 flex-1">
        <h3 id="default-h" className="text-sm font-semibold">
          Project default
        </h3>
        <p className="truncate text-xs text-fg-muted">
          {has ? `${summary(d!.policy)}${d!.previewsOnly ? ", PR previews only" : ""}` : "None: services without their own policy are public."}
        </p>
      </div>
      {has && (
        <Button size="xs" variant="ghost" disabled={!!readOnly} onClick={remove} className="hover:not-disabled:text-danger">
          Remove…
        </Button>
      )}
      <Button size="xs" disabled={!!readOnly} onClick={() => setEditing(true)}>
        {has ? "Edit…" : "Set…"}
      </Button>
      {editing && <DefaultDialog projectId={projectId} start={d} view={view} defaultSession={defaultSession} onClose={() => setEditing(false)} onSaved={refresh} />}
    </section>
  );
}

function DefaultDialog({
  projectId,
  start,
  view,
  defaultSession,
  onClose,
  onSaved,
}: {
  projectId: string;
  start?: ProjectDflt;
  view: AccessView;
  defaultSession: number;
  onClose(): void;
  onSaved(): void;
}) {
  const qc = useQueryClient();
  const [policy, setPolicy] = useState<AccessPolicy>(() => (start?.policy?.protected ? start.policy : { ...PUBLIC, protected: true, methods: { kild: {} } }));
  const [previewsOnly, setPreviewsOnly] = useState(start?.previewsOnly ?? true);
  const [open, setOpen] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const invalid = Object.keys(policyErrors(policy)).length > 0;
  // Unmount after the close transition, so it animates out.
  const close = () => {
    setOpen(false);
    setTimeout(onClose, 200);
  };

  const save = async () => {
    setError(null);
    try {
      qc.setQueryData(accessKey.default(projectId), await accessApi.setDefault(projectId, { policy, previewsOnly }));
      onSaved();
      toast({ tone: "success", title: "Project default saved", description: "Services without a policy of their own follow it now." });
      close();
    } catch (e) {
      setError(errorText(e));
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && close()}
      title="Project default"
      description="Applies to every service of the project that sets no policy of its own. Shared passwords and machine tokens are per service."
      size="md"
      footer={
        <>
          <Button size="sm" variant="ghost" onClick={close}>
            Cancel
          </Button>
          <Button size="sm" variant="primary" disabled={invalid} onClick={save}>
            Save default
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <div className="flex items-center justify-between gap-3">
          <Segmented
            size="sm"
            aria-label="Who can open"
            value={policy.protected ? "protected" : "public"}
            onChange={(v) => setPolicy({ ...policy, protected: v === "protected" })}
            items={[
              { value: "public", label: "Public" },
              { value: "protected", label: "Protected" },
            ]}
          />
          <div className="flex items-center gap-2 text-xs text-fg-muted">
            <span aria-hidden>PR previews only</span>
            <Switch checked={previewsOnly} onCheckedChange={setPreviewsOnly} aria-label="PR previews only" />
          </div>
        </div>
        {policy.protected && <PolicyEditor value={policy} onChange={setPolicy} ready={view.ready} suggest={view.suggest} defaultSession={defaultSession} />}
        <ErrorNote text={error} />
      </div>
    </Dialog>
  );
}
