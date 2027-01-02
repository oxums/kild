// Lights the dots around a card when its state changes colour (engine/DotLayer.tsx). Shows nothing itself.
import { useEffect, useRef } from "react";
import { usePlacesPending } from "@/nodes/placement-queries";
import type { StateTone } from "@/ui/status";
import { useCanvasEnv } from "./ctx";
import type { CanvasStore } from "./engine/store";

export function StateDots({ store, id, tone, loading }: { store: CanvasStore; id: string; tone: StateTone; loading?: boolean }) {
  // Where it runs is part of its state. Until everything is known a change is only loading.
  const pending = usePlacesPending(useCanvasEnv()) || loading;
  const was = useRef<StateTone>(undefined);
  useEffect(() => {
    if (pending) return;
    if (was.current && was.current !== tone) store.light(id, was.current, tone);
    was.current = tone;
  }, [store, id, tone, pending]);
  return null;
}
