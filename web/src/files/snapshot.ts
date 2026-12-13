// The volume "Snapshot" entry point (panel button, card menu, palette). The
// storage agent owns snapshots (src/buckets/snapshots); this only reads their
// cached capability so the entry is disabled with the reason when the volume
// driver can't snapshot, before anyone clicks.
import { queryClient } from "@/app/queryClient";
import { qkb } from "@/buckets/queries";
import type { SnapshotCapability } from "@/buckets/types";

/** Why a snapshot can't be taken (from the cached capability), or false; unknown counts as possible (takeSnapshot checks again). */
export function snapshotBlocked(envId: string, volumeId: string): string | false {
  const cap = queryClient.getQueryData<SnapshotCapability>(qkb.snapshotCap(envId, volumeId));
  return cap && !cap.supported ? [cap.reason ?? "This volume's driver can't take snapshots.", cap.fix].filter(Boolean).join(" ") : false;
}
