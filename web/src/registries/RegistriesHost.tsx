// Mounted once in the app shell: draws the registry login sheet, whose code
// loads when it is first opened.
import { lazy, Suspense } from "react";
import { closeLogin, useLoginUi } from "./store";

const LoginSheet = lazy(() => import("./LoginSheet").then((m) => ({ default: m.LoginSheet })));

export function RegistriesHost() {
  const ui = useLoginUi();
  return <Suspense fallback={null}>{ui && <LoginSheet key={ui.seq} ask={ui.ask} open={ui.open} onClose={() => closeLogin(ui.seq)} />}</Suspense>;
}
