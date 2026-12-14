// Mounted once in the app shell: the deploy-gates sheet and its dialogs, and the
// live events that keep them current. The surfaces load on first open.
import { useQueryClient } from "@tanstack/react-query";
import { lazy, Suspense, useState } from "react";
import { useAppContext } from "@/app/context";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { useTopic } from "@/live/LiveProvider";
import { gatesKey } from "./api";
import { setGatesUi, useGatesUi } from "./store";

const GatesSheet = lazy(() =>
  import("./GatesSheet").then((m) => ({ default: m.GatesSheet })),
);
const ScheduleDialog = lazy(() =>
  import("./ScheduleDialog").then((m) => ({ default: m.ScheduleDialog })),
);
const BreakGlassDialog = lazy(() =>
  import("./BreakGlassDialog").then((m) => ({ default: m.BreakGlassDialog })),
);

/** Events on env.<id> that change what the gates sheet shows. */
export const GATES_EVENTS = new Set([
  "gates.policy.updated",
  "schedule.updated",
  "deployment.updated",
  "deployment.created",
  "change_request.updated",
]);

/** The latest non-null value: a closed surface keeps its content while its exit animation plays. */
function useLast<T>(v: T | null): T | null {
  const [last, setLast] = useState(v);
  if (v && v !== last) setLast(v);
  return v ?? last;
}

export function GatesHost() {
  const ctx = useAppContext();
  const qc = useQueryClient();
  const envId = ctx.envId ?? undefined;
  // Invalidating marks stale; it refetches only while the sheet shows it.
  useTopic(
    envId ? `env.${envId}` : null,
    (ev: Event) =>
      GATES_EVENTS.has(ev.kind) &&
      void qc.invalidateQueries({ queryKey: gatesKey(envId!) }),
  );
  const ui = useGatesUi();
  const sheet = useLast(ui.sheet);
  const schedule = useLast(ui.schedule);
  const breakGlass = useLast(ui.breakGlass);
  return (
    <Suspense fallback={null}>
      {sheet && (
        <GatesSheet
          key={sheet.envId}
          envId={sheet.envId}
          focus={sheet.focus}
          open={!!ui.sheet}
          onClose={() => setGatesUi({ sheet: null })}
        />
      )}
      {schedule && (
        <ScheduleDialog
          key={schedule.seq}
          envId={schedule.envId}
          open={!!ui.schedule}
          onClose={() => setGatesUi({ schedule: null })}
        />
      )}
      {breakGlass && (
        <BreakGlassDialog
          key={breakGlass.seq}
          envId={breakGlass.envId}
          deploymentId={breakGlass.deploymentId}
          name={breakGlass.name}
          waitingFor={breakGlass.waitingFor}
          open={!!ui.breakGlass}
          onClose={() => setGatesUi({ breakGlass: null })}
        />
      )}
    </Suspense>
  );
}
