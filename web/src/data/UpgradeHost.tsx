// Mounted once in the app shell: the sheet of a database's guided Postgres
// upgrade, opened from the Image section, the canvas menu or the palette. It
// loads on first open, so the shell carries only this file and the store.
import { lazy, Suspense, useState } from "react";
import { setUpgradeUi, useUpgradeUi } from "./store";

const UpgradeSheet = lazy(() => import("./UpgradeSheet").then((m) => ({ default: m.UpgradeSheet })));

export function UpgradeHost() {
  const { open } = useUpgradeUi();
  // A closed sheet keeps its content while its exit animation plays.
  const [last, setLast] = useState(open);
  if (open && open !== last) setLast(open);
  const shown = open ?? last;
  return <Suspense fallback={null}>{shown && <UpgradeSheet key={shown.seq} envId={shown.envId} id={shown.id} image={shown.image} open={!!open} onClose={() => setUpgradeUi({ open: null })} />}</Suspense>;
}
