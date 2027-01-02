// "Build list" in a service's Build settings (D493, x-ui.widget "buildlist"):
// its own list, or the one it inherits, and where its next build would run by
// it. Nothing at all while there is one machine and nothing was chosen.
import type { ReactNode } from "react";
import { SettingLink } from "@/settings/SettingLink";
import { FieldTitle } from "@/ui/input";
import { Select } from "@/ui/select";
import { useBuildLists, useWhere } from "./api";
import { draftOf } from "./logic";
import { WhereLine } from "./parts";

export function BuildListField({ value, onChange, readOnly, label, hint, resourceId, envId }: { value: unknown; onChange(v: string): void; readOnly?: boolean; label: ReactNode; hint?: ReactNode; resourceId?: string; envId?: string }) {
  const lists = useBuildLists({ environmentId: envId }, false, !!envId).data;
  const own = typeof value === "string" ? value.trim() : "";
  const shown = !!lists && (lists.offered || !!own);
  const mine = own ? lists?.items.find((l) => l.id === own || l.name.toLowerCase() === own.toLowerCase()) : undefined;
  // What is staged counts, not what is deployed: the list is sent along.
  const used = mine ?? lists?.items.find((l) => l.default);
  const draft = useWhere(shown && used && resourceId ? { list: draftOf(used), id: used.id, serviceId: resourceId } : undefined);
  if (!shown) return null;
  const inherited = lists.items.find((l) => l.default)?.name ?? "Default";
  const gone = own && !mine ? [{ value: own, label: own, badge: "Gone", badgeTone: "warn" as const }] : [];
  return (
    <div className="flex flex-col gap-1.5 pb-3">
      <FieldTitle label={label} hint={hint} className="text-xs font-medium text-fg-muted" />
      <Select aria-label="Build list" value={mine?.id ?? own} disabled={readOnly} onChange={onChange} items={[{ value: "", label: `As its environment: ${inherited}` }, ...lists.items.map((l) => ({ value: l.id, label: l.name })), ...gone]} />
      {resourceId && <WhereLine where={draft.data} error={draft.error} busy={draft.isPlaceholderData} />}
      {gone.length > 0 && <p className="text-2xs leading-4 text-pretty text-warning">There is no such list any more, so it builds by {inherited}. Choose another one, or make it on <SettingLink k="build.list" />.</p>}
    </div>
  );
}
