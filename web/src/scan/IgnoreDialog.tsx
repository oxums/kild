// Ignore one vulnerability in a project: a reason (Dependabot's dismissal
// reasons) and an expiry are required, so an ignore is looked at again
// instead of forgotten; a short note is optional (280 characters, as GitHub).
import { useQueryClient } from "@tanstack/react-query";
import { EyeOff } from "lucide-react";
import { useState } from "react";
import { ErrorNote } from "@/envs/parts";
import { errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input, Textarea } from "@/ui/input";
import { Select } from "@/ui/select";
import { toast } from "@/ui/toast";
import { REASONS, scanApi, type IgnoreReason, type ScanFinding } from "./api";

const day = (d: Date) => d.toISOString().slice(0, 10);

export function IgnoreDialog({ projectId, finding, open, onClose }: { projectId: string; finding: ScanFinding | null; open: boolean; onClose: () => void }) {
  const days = useSetting("ui.scan.ignore_days");
  const [reason, setReason] = useState<IgnoreReason | null>(null);
  const [expires, setExpires] = useState(() => day(new Date(Date.now() + days * 86_400_000)));
  const [note, setNote] = useState("");
  const [error, setError] = useState<string | null>(null);
  const qc = useQueryClient();
  const [today] = useState(() => day(new Date()));
  const [max] = useState(() => day(new Date(Date.now() + 365 * 86_400_000)));
  const save = async () => {
    if (!finding || !reason) return;
    setError(null);
    try {
      // The end of the chosen day, in the viewer's time zone.
      await scanApi.ignore(projectId, { vuln: finding.id, reason, note: note.trim() || undefined, expires: new Date(`${expires}T23:59:59`).toISOString() });
      void qc.invalidateQueries({ queryKey: ["scan"] });
      toast({ title: `${finding.id} is ignored until ${new Date(`${expires}T12:00`).toLocaleDateString()}`, tone: "success" });
      onClose();
    } catch (e) {
      setError(errorText(e));
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={finding ? `Ignore ${finding.id}?` : "Ignore"}
      description={finding ? `In ${finding.package} ${finding.version}. It stops counting toward this project's scan policy until it expires, in every image of the project.` : undefined}
      footer={
        <>
          <Button size="sm" variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button size="sm" icon={EyeOff} disabled={!reason || !expires} onClick={save}>
            Ignore
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        <Field label="Reason" hint={REASONS.find((r) => r.value === reason)?.hint ?? "Required, so the next person knows why."}>
          <Select aria-label="Reason" value={reason} onChange={setReason} placeholder="Choose a reason…" items={REASONS.map((r) => ({ value: r.value, label: r.label, description: r.hint }))} />
        </Field>
        <Field label="Until" hint="It counts again after this day. At most a year." htmlFor="scan-ignore-until">
          <Input id="scan-ignore-until" type="date" mono value={expires} min={today} max={max} onChange={(e) => setExpires(e.target.value)} />
        </Field>
        <Field label="Note" hint={`${280 - note.length} characters left`}>
          <Textarea aria-label="Note" value={note} maxLength={280} rows={2} placeholder="Optional: a link or a word for the next person" onChange={(e) => setNote(e.target.value)} />
        </Field>
        <ErrorNote text={error} />
      </div>
    </Dialog>
  );
}
