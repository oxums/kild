// Mounted once in the app shell: the assistant panel loads on first open, so
// the shell's bundle carries only this file and the store.
import { lazy, Suspense, useState } from "react";
import { useAssistant } from "./store";

const AssistantPanel = lazy(() => import("./AssistantPanel").then((m) => ({ default: m.AssistantPanel })));

export function AssistantHost() {
  const { open } = useAssistant();
  const [loaded, setLoaded] = useState(open);
  if (open && !loaded) setLoaded(true);
  if (!loaded) return null;
  return (
    <Suspense fallback={null}>
      <AssistantPanel />
    </Suspense>
  );
}
