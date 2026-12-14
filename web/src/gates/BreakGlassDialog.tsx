// Break glass: start one waiting deployment past approvals and windows. The
// reason is kept in the audit log and sent to the project as a critical
// notification (GitHub's "allow administrators to bypass", made explicit).
import { useQueryClient } from "@tanstack/react-query";
import { Siren } from "lucide-react";
import { useState } from "react";
import { qk } from "@/api/queries";
import { ErrorNote } from "@/envs/parts";
import { errorText } from "@/panel/ops";
import { Dialog } from "@/ui/dialog";
import { HoldButton } from "@/ui/confirm";
import { Button } from "@/ui/button";
import { Textarea } from "@/ui/input";
import { toast } from "@/ui/toast";
import { gatesApi, gatesKey } from "./api";

export function BreakGlassDialog({
  envId,
  deploymentId,
  name,
  waitingFor,
  open,
  onClose,
}: {
  envId: string;
  deploymentId: string;
  name: string;
  waitingFor?: string;
  open: boolean;
  onClose: () => void;
}) {
  const [reason, setReason] = useState("");
  const [error, setError] = useState<string | null>(null);
  // HoldButton fires once; a new key re-arms it after a failed try.
  const [attempt, setAttempt] = useState(0);
  const qc = useQueryClient();
  const go = async () => {
    setError(null);
    try {
      await gatesApi.breakGlass(deploymentId, reason.trim());
      void qc.invalidateQueries({ queryKey: gatesKey(envId) });
      void qc.invalidateQueries({ queryKey: qk.env(envId) });
      toast({
        title: `${name} is starting`,
        description:
          "Break glass was recorded in the audit log and announced to the project.",
        tone: "success",
      });
      onClose();
    } catch (e) {
      setError(errorText(e));
      setAttempt((n) => n + 1);
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={`Break glass for ${name}?`}
      description={
        waitingFor
          ? `It waits because: ${waitingFor}`
          : "It starts past approvals and windows."
      }
      footer={
        <div className="flex items-center justify-end gap-2">
          <Button size="sm" variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <HoldButton
            key={attempt}
            disabled={!reason.trim()}
            onConfirm={() => void go()}
          >
            <Siren size={14} aria-hidden /> Hold to start now
          </HoldButton>
        </div>
      }
    >
      <div className="flex flex-col gap-2">
        <Textarea
          // oxlint-disable-next-line jsx-a11y/no-autofocus -- the reason is the only thing to fill in
          autoFocus
          value={reason}
          maxLength={2000}
          placeholder="Why can't this wait? Everyone in the project sees it."
          aria-label="Reason"
          onChange={(e) => setReason(e.target.value)}
        />
        <p className="text-2xs text-fg-subtle">
          The override covers this deployment only. The audit log keeps who,
          when and why.
        </p>
        <ErrorNote text={error} />
      </div>
    </Dialog>
  );
}
