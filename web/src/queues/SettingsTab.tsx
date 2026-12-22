// Settings: Connection first (the address services use, its tokens copied
// without ever being shown, Rotate tokens), the connection string for SQS
// clients, then the generic schema form for
// the queue kind (delivery, messages, push; staged like every edit), then the
// danger zone.
import { Eraser, KeyRound, Trash2 } from "lucide-react";
import type { ReactNode } from "react";
import { runAction } from "@/actions/registry";
import { useResource } from "@/api/queries";
import { CompatSection } from "@/compat/Section";
import { CopyButton } from "@/panel/CopyButton";
import { SettingsTab } from "@/panel/SettingsTab";
import { Button } from "@/ui/button";
import { Tip } from "@/ui/tooltip";
import { queuesApi } from "./api";
import { notDeployed, useQueue } from "./queries";
import { openQueueDialog } from "./store";

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex h-7 items-center gap-2 text-xs">
      <span className="w-36 shrink-0 font-mono text-[11px] text-fg-subtle">{label}</span>
      {children}
    </div>
  );
}

function Connection({ queueId }: { queueId: string }) {
  const q = useQueue(queueId);
  const v = q.data;
  if (!v)
    return (
      <p className="rounded-md bg-tint/[0.03] px-3 py-2.5 text-xs text-fg-subtle">
        {q.isError && !notDeployed(q.error) ? "Couldn't load the queue's address." : "Its address and tokens exist once the queue is deployed."}
      </p>
    );
  const token = (which: "token" | "publishToken") => () => queuesApi.connection(queueId).then((c) => c[which]);
  return (
    <div className="flex flex-col gap-0.5">
      <Row label="QUEUE_URL">
        <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-fg-muted select-all" title={v.url}>
          {v.url}
        </span>
        <CopyButton text={v.url} what="QUEUE_URL" />
      </Row>
      <Row label="QUEUE_TOKEN">
        <span className="min-w-0 flex-1 text-fg-subtle">Publish and consume · never shown</span>
        <CopyButton text={token("token")} what="QUEUE_TOKEN" />
      </Row>
      <Row label="QUEUE_PUBLISH_TOKEN">
        <span className="min-w-0 flex-1 text-fg-subtle">Publish only · never shown</span>
        <CopyButton text={token("publishToken")} what="QUEUE_PUBLISH_TOKEN" />
      </Row>
      <div className="mt-2 flex items-center gap-2">
        <span className="flex-1 text-2xs text-pretty text-fg-subtle">
          Services connected on the canvas get these as variables. Token generation <span className="font-mono tabular">{v.tokenGeneration}</span>.
        </span>
        <Tip content="Revokes every token of this queue at once">
          <Button size="xs" variant="secondary" icon={KeyRound} onClick={() => openQueueDialog({ kind: "rotate", queueId })}>
            Rotate tokens…
          </Button>
        </Tip>
      </div>
    </div>
  );
}

export function QueueSettingsTab({ envId, queueId }: { envId: string; queueId: string }) {
  const r = useResource(envId, queueId);
  const deployed = !!useQueue(queueId).data;
  if (!r) return null;
  return (
    <div className="flex flex-col gap-5">
      <section className="flex flex-col gap-2">
        <h3 className="text-xs font-medium text-fg-muted">Connection</h3>
        <Connection queueId={queueId} />
      </section>
      <CompatSection envId={envId} id={queueId} kind="queue" />
      <SettingsTab envId={envId} resource={r} />
      <section className="flex flex-col gap-2 rounded-lg p-3 shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_30%,transparent)]">
        <h3 className="text-xs font-medium text-danger">Danger zone</h3>
        <div className="flex flex-wrap gap-2">
          <Button size="sm" variant="secondary" icon={Eraser} disabled={!deployed} onClick={() => openQueueDialog({ kind: "purge", queueId })}>
            Purge messages…
          </Button>
          <Button size="sm" variant="secondary" icon={Trash2} onClick={() => runAction("service.delete", { targets: [queueId] })}>
            Delete queue…
          </Button>
        </div>
      </section>
    </div>
  );
}
