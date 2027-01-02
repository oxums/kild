// "Which fit?" on the Nodes page: the same question as `kild nodes match`, to try
// out what a service, a step or a cron could ask for. Nothing is saved.
import { Terminal } from "lucide-react";
import { useState } from "react";
import { copy } from "@/panel/ops";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import type { Needs } from "./api";
import { commandOf } from "./logic";
import { NeedsEditor } from "./NeedsEditor";

const NOTHING: Needs = {};

export function FitDialog({ open, onClose }: { open: boolean; onClose(): void }) {
  // Kept while the page is open, so that a look at a node does not lose it.
  const [needs, setNeeds] = useState(NOTHING);
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="Which nodes fit?"
      size="lg"
      footer={
        <>
          <Button variant="ghost" icon={Terminal} onClick={() => copy(commandOf(needs), "the command")}>
            Copy command
          </Button>
          <Button onClick={onClose}>Done</Button>
        </>
      }
    >
      {open && <NeedsEditor value={needs} onChange={setNeeds} />}
    </Dialog>
  );
}
