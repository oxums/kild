// Settings: the connection string for Redis clients, the generic schema form
// for the kv kind (largest value, default expiry; staged like every edit), the limits the server enforces, then the
// danger zone (Clear a namespace, Rotate tokens, Delete the store).
import { Eraser, KeyRound, Trash2 } from "lucide-react";
import { runAction } from "@/actions/registry";
import { useResource } from "@/api/queries";
import { CompatSection } from "@/compat/Section";
import { bytes } from "@/lib/format";
import { SettingsTab } from "@/panel/SettingsTab";
import { Button } from "@/ui/button";
import { compact, span } from "./logic";
import { useKV } from "./queries";
import { openKVDialog } from "./store";

export function KVSettingsTab({ envId, kvId }: { envId: string; kvId: string }) {
  const r = useResource(envId, kvId);
  const v = useKV(kvId).data;
  if (!r) return null;
  const s = v?.settings;
  return (
    <div className="flex flex-col gap-5">
      <CompatSection envId={envId} id={kvId} kind="kv" />
      <SettingsTab envId={envId} resource={r} />
      {s && (
        <section className="flex flex-col gap-1.5">
          <h3 className="text-xs font-medium text-fg-muted">Limits in effect</h3>
          <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-xs">
            <dt className="text-fg-subtle">Largest value</dt>
            <dd className="font-mono text-fg-muted">{bytes(s.valueMaxBytes)}</dd>
            <dt className="text-fg-subtle">Default expiry</dt>
            <dd className="font-mono text-fg-muted">{s.defaultTtlMs ? span(s.defaultTtlMs) : "never"}</dd>
            <dt className="text-fg-subtle">Longest key</dt>
            <dd className="font-mono text-fg-muted">{s.keyMaxBytes} bytes (kv.key.max_bytes)</dd>
            <dt className="text-fg-subtle">Keys a page</dt>
            <dd className="font-mono text-fg-muted">{compact(s.listMax)} (kv.list.max)</dd>
            <dt className="text-fg-subtle">Operations a bulk call</dt>
            <dd className="font-mono text-fg-muted">{compact(s.bulkMax)} (kv.bulk.max)</dd>
          </dl>
        </section>
      )}
      <section className="flex flex-col gap-2 rounded-lg p-3 shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_30%,transparent)]">
        <h3 className="text-xs font-medium text-danger">Danger zone</h3>
        <div className="flex flex-wrap gap-2">
          <Button size="sm" variant="secondary" icon={Eraser} disabled={!v} onClick={() => openKVDialog({ kind: "clear", kvId })}>
            Clear a namespace…
          </Button>
          <Button size="sm" variant="secondary" icon={KeyRound} disabled={!v} onClick={() => openKVDialog({ kind: "rotate", kvId })}>
            Rotate tokens…
          </Button>
          <Button size="sm" variant="secondary" icon={Trash2} onClick={() => runAction("service.delete", { targets: [kvId] })}>
            Delete store…
          </Button>
        </div>
      </section>
    </div>
  );
}
