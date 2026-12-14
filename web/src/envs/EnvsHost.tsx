// Mounted once in the app shell: renders whichever environment surface is open
// and keeps change requests and previews live. The dialogs load on first open.
import { lazy, Suspense, useState } from "react";
import { useAppContext } from "@/app/context";
import { LifeHost } from "./life/LifeHost";
import { useEnvsLive } from "./live";
import { setEnvsUi, useEnvsUi } from "./store";

const DuplicateDialog = lazy(() => import("./DuplicateDialog").then((m) => ({ default: m.DuplicateDialog })));
const SyncDialog = lazy(() => import("./SyncDialog").then((m) => ({ default: m.SyncDialog })));
const ProtectionDialog = lazy(() => import("./ProtectionDialog").then((m) => ({ default: m.ProtectionDialog })));
const RequestsSheet = lazy(() => import("./RequestsSheet").then((m) => ({ default: m.RequestsSheet })));
const NameDialog = lazy(() => import("./NameDialog").then((m) => ({ default: m.NameDialog })));
const PreviewsSheet = lazy(() => import("@/previews/PreviewsSheet").then((m) => ({ default: m.PreviewsSheet })));

/** The latest non-null value: a closed surface keeps its content while its exit animation plays. */
function useLast<T>(v: T | null): T | null {
  const [last, setLast] = useState(v);
  if (v && v !== last) setLast(v);
  return v ?? last;
}

export function EnvsHost() {
  const ctx = useAppContext();
  useEnvsLive(ctx.projectId ?? undefined, ctx.envId ?? undefined);
  const ui = useEnvsUi();
  const duplicate = useLast(ui.duplicate);
  const sync = useLast(ui.sync);
  const protection = useLast(ui.protection);
  const requests = useLast(ui.requests);
  const name = useLast(ui.name);
  const previews = useLast(ui.previews);
  return (
    <Suspense fallback={null}>
      {duplicate && <DuplicateDialog key={duplicate.seq} envId={duplicate.envId} open={!!ui.duplicate} onClose={() => setEnvsUi({ duplicate: null })} />}
      {sync && <SyncDialog key={sync.seq} envId={sync.envId} from={sync.from} open={!!ui.sync} onClose={() => setEnvsUi({ sync: null })} />}
      {protection && <ProtectionDialog key={protection.seq} envId={protection.envId} open={!!ui.protection} onClose={() => setEnvsUi({ protection: null })} />}
      {requests && <RequestsSheet key={requests.envId} envId={requests.envId} ask={requests.ask} open={!!ui.requests} onClose={() => setEnvsUi({ requests: null })} />}
      {name && <NameDialog key={name.seq} projectId={name.projectId} envId={name.envId} open={!!ui.name} onClose={() => setEnvsUi({ name: null })} />}
      {previews && <PreviewsSheet projectId={previews.projectId} focus={previews.focus} open={!!ui.previews} onClose={() => setEnvsUi({ previews: null })} />}
      <LifeHost />
    </Suspense>
  );
}
