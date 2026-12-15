// "Fix volume permissions…" (D71): the volume menu, the volume panel, the
// palette and a crash's "permission denied" hint all call fixPermissions. It
// asks the server who should own the files (the service's volumeOwner, a
// numeric runAsUser, or the user its workload runs as), lets the user change
// that in the confirmation, then walks the volume on the server; progress goes
// to the service's logs and the toast offers the restart that picks it up.
import { useQuery } from "@tanstack/react-query";
import { useId, useState } from "react";
import { queryClient } from "@/app/queryClient";
import { buckets } from "@/buckets/api";
import type { VolumeOwner } from "@/buckets/types";
import * as canvasOps from "@/canvas/ops";
import { errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { Field, Input } from "@/ui/input";
import { toast } from "@/ui/toast";

const qkOwner = (envId: string, volumeId: string) => ["volume-owner", envId, volumeId] as const;
const ownerQuery = (envId: string, volumeId: string) => ({ queryKey: qkOwner(envId, volumeId), queryFn: () => buckets.volumeOwner(envId, volumeId), staleTime: 30_000 });

/** The owner suggestion, for the panel button's tip and the disabled reason. */
export const useVolumeOwner = (envId: string, volumeId: string, enabled = true) => useQuery({ ...ownerQuery(envId, volumeId), enabled });

/** Why the fix can't run (from the cached suggestion), or false; unknown counts as possible (fixPermissions checks again). */
export function permsBlocked(envId: string, volumeId: string): string | false {
  const o = queryClient.getQueryData<VolumeOwner>(qkOwner(envId, volumeId));
  return o && !o.supported ? (o.reason ?? "This volume's driver can't change owners.") : false;
}

const OWNER = /^\d{1,10}(:\d{1,10})?$/;
const sourceText: Record<string, string> = { volumeOwner: "its Volume owner setting", runAsUser: "its Run as user setting", workload: "the user it runs as" };

/** One line for the panel button's tip. */
export function ownerTip(o: VolumeOwner | undefined): string {
  if (!o) return "Give every file to the user the service runs as";
  if (!o.supported) return o.reason ?? "This volume's driver can't change owners";
  return o.owner ? `Give every file to ${o.owner}${o.service && o.source ? `, ${sourceText[o.source]} in ${o.service}` : ""}` : "Give every file to a user you pick";
}

/** The confirmation's body: what happens, and the owner, editable. */
function FixBody({ vol, o, onOwner }: { vol: string; o: VolumeOwner; onOwner(v: string): void }) {
  const id = useId();
  const [owner, setOwner] = useState(o.owner ?? "");
  const bad = owner.trim() !== "" && !OWNER.test(owner.trim());
  return (
    <div className="flex flex-col gap-3">
      <p>
        Every file and folder in <span className="font-medium text-fg">{vol}</span> will belong to the user below, recursively. Symbolic links are never followed. Big volumes take a while; progress shows in{" "}
        {o.service ?? "the service"}'s logs.
      </p>
      <Field
        label="Owner (uid:gid)"
        htmlFor={id}
        error={bad ? "Numbers only: uid or uid:gid, like 1000:1000" : undefined}
        hint={o.owner && owner.trim() === o.owner ? `From ${sourceText[o.source ?? ""] ?? "the service"}${o.service ? ` (${o.service})` : ""}` : "The image's documentation names it, or run id in its shell"}
      >
        <Input
          id={id}
          mono
          autoComplete="off"
          spellCheck={false}
          placeholder="1000:1000"
          value={owner}
          aria-invalid={bad}
          onChange={(e) => {
            setOwner(e.target.value);
            onOwner(e.target.value);
          }}
        />
      </Field>
      <p className="text-fg-subtle">Restart {o.service ?? "the service"} afterwards so it picks the change up.</p>
    </div>
  );
}

/** Asks, then gives every file of the volume to the chosen owner. */
export async function fixPermissions(envId: string, volumeId: string): Promise<void> {
  const vol = canvasOps.volumeOf(envId, volumeId)?.volume.name ?? "the volume";
  let o: VolumeOwner;
  try {
    o = await queryClient.fetchQuery({ ...ownerQuery(envId, volumeId), staleTime: 0 });
  } catch (e) {
    toast({ title: `Couldn't check ${vol}`, description: errorText(e), tone: "danger" });
    return;
  }
  if (!o.supported) {
    toast({ title: `${vol}'s driver can't change owners`, description: o.reason, tone: "danger" });
    return;
  }
  const pick = { owner: o.owner ?? "" };
  const ok = await confirm({
    title: `Fix permissions of ${vol}?`,
    body: <FixBody vol={vol} o={o} onOwner={(v) => (pick.owner = v)} />,
    confirmLabel: "Fix permissions",
    danger: true,
  });
  if (!ok) return;
  const owner = pick.owner.trim();
  if (!OWNER.test(owner)) {
    toast({ title: "Nothing changed", description: `“${owner || "(empty)"}” isn't an owner: write uid or uid:gid, like 1000:1000, then try again.`, tone: "danger" });
    return;
  }
  const svc = o.service ?? "the service";
  await toast
    .promise(buckets.fixVolumePermissions(envId, volumeId, { owner }), {
      loading: `Fixing permissions of ${vol}…`,
      success: (r) => ({
        title: `${vol} now belongs to ${r.owner}`,
        description: `${r.changed.toLocaleString()} of ${r.files.toLocaleString()} files changed in ${(r.durationMs / 1000).toFixed(1)} s.${r.skipped ? ` ${r.skipped} vanished mid-walk; run it again to catch them.` : ""} Restart ${svc} to use it.`,
        action: r.serviceId ? { label: `Restart ${svc}`, onClick: () => void canvasOps.restart(envId, [r.serviceId!]) } : undefined,
      }),
      error: (e) => ({ title: `Couldn't fix ${vol}`, description: errorText(e) }),
    })
    .catch(() => undefined); // the toast already says why
}

/** The volume a deployment's "permission denied" hint names (core/deploy volhint.go), by name and mount path. */
export function permHintVolume(message: string | undefined): { name: string; path: string } | undefined {
  const m = /could not write volume (.+?) at (\S+) \(permission denied\)/.exec(message ?? "");
  return m ? { name: m[1]!, path: m[2]! } : undefined;
}
