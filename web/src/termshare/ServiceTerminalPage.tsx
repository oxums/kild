// A service's terminal filling a browser tab (serviceTerminalRoute): where a
// claimed guest session goes on, with what was on its screen. The same frame
// and terminal as a sandbox's tab.
import { Box } from "lucide-react";
import { useState } from "react";
import { useEnvironmentView } from "@/api/queries";
import { SandboxTerminal } from "@/sandboxes/SandboxTerminal";
import { TerminalFrame } from "@/sandboxes/TerminalPage";
import type { ShellSnapshot } from "@/shell-tab/protocol";
import { errText } from "@/traces/http";
import { EmptyState } from "@/ui/empty-state";

export function ServiceTerminalPage({ projectId, envId, id, session }: { projectId: string; envId: string; id: string; session?: string }) {
  const env = useEnvironmentView(envId);
  const r = env.data?.resources.find((x) => x.id === id);
  const [snap, setSnap] = useState<ShellSnapshot>();
  const e = encodeURIComponent;
  const name = r?.name ?? "Service";
  return (
    <TerminalFrame mark={<Box size={14} className="shrink-0 text-fg-subtle" aria-hidden />} name={name} snap={snap} dashboard={`/p/${e(projectId)}/e/${e(envId)}?sel=${e(id)}&tab=shell`}>
      {env.error && !env.data ? (
        <EmptyState icon={Box} title="Couldn't load the service" body={errText(env.error)} />
      ) : env.data && !r ? (
        <EmptyState icon={Box} title="This service is gone" body="It was deleted, or it isn't in this environment. Its terminals ended with it." />
      ) : (
        // Attached at once: the shell waits only for terminal.reconnect_grace.
        <SandboxTerminal id={id} name={name} path={`/v1/resources/${e(id)}/shell`} sessionId={session} standalone onSnapshot={setSnap} />
      )}
    </TerminalFrame>
  );
}
