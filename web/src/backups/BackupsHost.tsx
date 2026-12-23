// Mounted once in the app shell: renders whichever backup surface is open
// (sheet, restore wizard, run log, Review after a swap). The screens load on
// first open, so the shell's bundle carries only this file and the store.
import { lazy, Suspense, useState } from "react";
import { setBackupsUi, useBackupsUi } from "./store";

const BackupsSheet = lazy(() => import("./BackupsSheet").then((m) => ({ default: m.BackupsSheet })));
const RestoreWizard = lazy(() => import("./RestoreWizard").then((m) => ({ default: m.RestoreWizard })));
const RunLogsDialog = lazy(() => import("./RunLogs").then((m) => ({ default: m.RunLogsDialog })));
const ReviewSheet = lazy(() => import("@/screens/ReviewSheet").then((m) => ({ default: m.ReviewSheet })));

/** The latest non-null value: a closed surface keeps its content while its exit animation plays. */
function useLast<T>(v: T | null): T | null {
  const [last, setLast] = useState(v);
  if (v && v !== last) setLast(v);
  return v ?? last;
}

export function BackupsHost() {
  const ui = useBackupsUi();
  const sheet = useLast(ui.sheet);
  const restore = useLast(ui.restore);
  const logs = useLast(ui.logs);
  const review = useLast(ui.review);
  // One boundary each: in a shared one the open sheet would vanish while the next screen's code loads, and come back over it for screen readers.
  return (
    <>
      <Suspense fallback={null}>{sheet && <BackupsSheet {...sheet} open={!!ui.sheet} />}</Suspense>
      <Suspense fallback={null}>{restore && <RestoreWizard key={restore.seq} {...restore} open={!!ui.restore} onClose={() => setBackupsUi({ restore: null })} />}</Suspense>
      <Suspense fallback={null}>{logs && <RunLogsDialog key={logs.backupId} {...logs} open={!!ui.logs} resourceId={sheet?.subject?.resourceId ?? ""} onClose={() => setBackupsUi({ logs: null })} />}</Suspense>
      <Suspense fallback={null}>{review && <ReviewSheet envId={review} open={!!ui.review} onOpenChange={(o) => !o && setBackupsUi({ review: null })} />}</Suspense>
    </>
  );
}
