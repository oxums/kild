// Mounted once in the app shell; the wizard itself loads on first open.
import { lazy, Suspense, useState } from "react";
import { openSaveTemplate, useSaveTemplate } from "./store";

const Wizard = lazy(() => import("./Wizard").then((m) => ({ default: m.SaveTemplateWizard })));

export function SaveTemplateHost() {
  const t = useSaveTemplate();
  const [last, setLast] = useState(t);
  if (t && t !== last) setLast(t);
  const shown = t ?? last; // keeps the content while the dialog animates out
  if (!shown) return null;
  return (
    <Suspense fallback={null}>
      <Wizard key={shown.seq} envId={shown.envId} open={!!t} onClose={() => openSaveTemplate(null)} />
    </Suspense>
  );
}
