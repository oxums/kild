// Mounted once (from ../EnvsHost): renders whichever envlife surface is open,
// keeps lifetimes, schedules and history live, and opens the lifetime dialog
// from an expiry notification's link (?lifetime=extend or ?lifetime=1).
import { lazy, Suspense, useEffect, useState } from "react";
import { useAppContext } from "@/app/context";
import { useLifeLive } from "./live";
import { setLifeUi, useLifeUi } from "./store";

const HistorySheet = lazy(() =>
  import("./HistorySheet").then((m) => ({ default: m.HistorySheet })),
);
const LifetimeDialog = lazy(() =>
  import("./LifetimeDialog").then((m) => ({ default: m.LifetimeDialog })),
);
const SleepDialog = lazy(() =>
  import("./SleepDialog").then((m) => ({ default: m.SleepDialog })),
);
const BranchDialog = lazy(() =>
  import("./BranchDialog").then((m) => ({ default: m.BranchDialog })),
);
const BranchingSheet = lazy(() =>
  import("./BranchingSheet").then((m) => ({ default: m.BranchingSheet })),
);

/** The latest non-null value: a closed surface keeps its content while its exit animation plays. */
function useLast<T>(v: T | null): T | null {
  const [last, setLast] = useState(v);
  if (v && v !== last) setLast(v);
  return v ?? last;
}

export function LifeHost() {
  const ctx = useAppContext();
  useLifeLive(ctx.projectId ?? undefined, ctx.envId ?? undefined);
  const envId = ctx.envId;
  useEffect(() => {
    if (!envId) return;
    const url = new URL(window.location.href);
    const v = url.searchParams.get("lifetime");
    if (!v) return;
    setLifeUi({ lifetime: { envId, extend: v === "extend" } });
    url.searchParams.delete("lifetime");
    window.history.replaceState(window.history.state, "", url);
  }, [envId]);

  const ui = useLifeUi();
  const history = useLast(ui.history);
  const lifetime = useLast(ui.lifetime);
  const sleep = useLast(ui.sleep);
  const branch = useLast(ui.branch);
  const branching = useLast(ui.branching);
  return (
    <Suspense fallback={null}>
      {history && (
        <HistorySheet
          key={history.seq}
          envId={history.envId}
          revision={history.revision}
          open={!!ui.history}
          onClose={() => setLifeUi({ history: null })}
        />
      )}
      {lifetime && (
        <LifetimeDialog
          key={lifetime.seq}
          envId={lifetime.envId}
          extend={lifetime.extend}
          open={!!ui.lifetime}
          onClose={() => setLifeUi({ lifetime: null })}
        />
      )}
      {sleep && (
        <SleepDialog
          key={sleep.seq}
          envId={sleep.envId}
          open={!!ui.sleep}
          onClose={() => setLifeUi({ sleep: null })}
        />
      )}
      {branch && (
        <BranchDialog
          key={branch.seq}
          envId={branch.envId}
          from={branch.from}
          open={!!ui.branch}
          onClose={() => setLifeUi({ branch: null })}
        />
      )}
      {branching && (
        <BranchingSheet
          key={branching.seq}
          projectId={branching.projectId}
          open={!!ui.branching}
          onClose={() => setLifeUi({ branching: null })}
        />
      )}
    </Suspense>
  );
}
