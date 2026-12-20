// Mounted once in the app shell: the open environment's rotation events (one
// subscription for every badge, dialog and history), and the rotation
// dialogs. Each view keeps its last request so it can animate out while
// another opens (Rotate → Schedule… swaps without a cut).
import { useState } from "react";
import { useAppContext } from "@/app/context";
import { useRotationLive } from "./api";
import { HistorySheet } from "./HistorySheet";
import { RotateDialog } from "./RotateDialog";
import { ScheduleDialog } from "./ScheduleDialog";
import { useRotationRequest, type RotationRequest, type RotationView } from "./store";

type Shown = RotationRequest & { n: number };

export function RotationHost() {
  useRotationLive(useAppContext().envId);
  const req = useRotationRequest();
  const [last, setLast] = useState<Partial<Record<RotationView, Shown>>>({});
  if (req && last[req.view] !== req) setLast({ ...last, [req.view]: req });
  const open = (v: RotationView) => !!req && req.view === v && req.n === last[v]?.n;
  return (
    <>
      {last.rotate && <RotateDialog key={last.rotate.n} req={last.rotate} open={open("rotate")} />}
      {last.schedule && <ScheduleDialog key={last.schedule.n} req={last.schedule} open={open("schedule")} />}
      {last.history && <HistorySheet key={last.history.n} req={last.history} open={open("history")} />}
    </>
  );
}
