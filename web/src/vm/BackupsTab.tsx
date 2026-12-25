// The Backups sheet's body as the machine's tab: the same timeline, policy and
// restores, in the panel instead of over it.
import { useQuery } from "@tanstack/react-query";
import { DatabaseBackup } from "lucide-react";
import { useState } from "react";
import { envQuery } from "@/api/queries";
import { BackupsBody } from "@/backups/BackupsSheet";
import { useBackupsLive } from "@/backups/live";
import { subjectOf } from "@/backups/logic";
import type { SheetTab } from "@/backups/store";
import { EmptyState } from "@/ui/empty-state";
import { Quiet } from "./parts";

export function BackupsTab({ envId, id, deployed }: { envId: string; id: string; deployed: boolean }) {
  useBackupsLive(envId);
  const subject = subjectOf(useQuery(envQuery(envId)).data, id);
  const [tab, setTab] = useState<SheetTab>("timeline");
  if (!subject) return null;
  if (!deployed) return <EmptyState icon={DatabaseBackup} title="Nothing to back up yet" body="Backups copy the machine's whole disk to another place. Deploy the machine first." />;
  return (
    // The timeline's sticky days are painted for the sheet's surface; here they lie on the page.
    <div className="flex flex-col gap-3 [&_h3.sticky]:bg-bg/90">
      <BackupsBody subject={subject} tab={tab} onTab={setTab} />
      <Quiet icon={DatabaseBackup}>A backup is the whole disk. Restoring one makes a second machine beside this one, which stays off until you deploy it, and changes nothing here.</Quiet>
    </div>
  );
}
