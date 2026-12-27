// A machine's settings that were read once, when it was made (checkVM in
// core/api/ops_vms.go refuses to change them): shown, not editable, with what
// to do instead.
import { Lock } from "lucide-react";
import type { ReactNode } from "react";
import type { Resource } from "@/api/types";
import { isMade } from "./logic";
import { Quiet } from "./parts";
import { useVM } from "./queries";

interface Made {
  locked?: { keys: readonly string[]; why: string };
  slots: Record<string, { node: ReactNode }>;
}

export function useMadeOnce(envId: string, r: Resource): Made {
  const v = useVM(envId, r.kind === "vm" ? r.id : "").data;
  if (r.kind !== "vm" || !isMade(r.status, v)) return { slots: {} };
  return {
    locked: { keys: ["image", "sshKeys", "cloudInit", "staticAddress"], why: "Read once, when the machine was made" },
    slots: {
      System: {
        node: (
          <div className="mb-3">
            <Quiet icon={Lock}>Fixed since the machine was made. Upgrade the system from inside, or add a second machine; a new key goes into ~/.ssh/authorized_keys on its console.</Quiet>
          </div>
        ),
      },
    },
  };
}
