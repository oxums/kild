// Mounted once in the app shell: the wizard and the dialogs of high
// availability, opened from the Data tab, the canvas menu or the palette. They
// load on first open, so the shell carries only this file and the store.
import { lazy, Suspense, useState } from "react";
import { setHaUi, useHaUi } from "../store";

const HaSheet = lazy(() => import("./HaSheet").then((m) => ({ default: m.HaSheet })));
const MoveDialog = lazy(() => import("./HaDialogs").then((m) => ({ default: m.MoveDialog })));

export function HaHost() {
  const { open } = useHaUi();
  // What was closed keeps its content while its exit animation plays.
  const [last, setLast] = useState(open);
  if (open && open !== last) setLast(open);
  const shown = open ?? last;
  if (!shown) return null;
  const { seq, view, ...rest } = shown;
  const p = { ...rest, open: !!open, onClose: () => setHaUi({ open: null }) };
  return <Suspense fallback={null}>{view === "wizard" ? <HaSheet key={seq} {...p} /> : <MoveDialog key={seq} view={view} {...p} />}</Suspense>;
}
