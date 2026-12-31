// Mounted once in the app shell: keeps placement current (one subscription
// instead of one per card), says how a move ended when nobody watches it and how
// a switch for a public port did, and draws the move sheet, whose code loads
// when it is first opened.
import { lazy, Suspense, useEffect, useRef, useState } from "react";
import { useAppContext } from "@/app/context";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import type { PortSwitch } from "@/ports/api";
import { tellSwitch } from "@/ports/ops";
import { toast } from "@/ui/toast";
import { closeMove, openMove, showEnd, useMoveUi } from "./move-store";
import type { Move } from "./placement-api";
import { isLive, moveEnd } from "./placement-logic";
import { applyMove, readEnvPlacement, readPlacement, usePlacementOn } from "./placement-queries";
import { useIsAdmin } from "./queries";

const MoveSheet = lazy(() => import("./MoveSheet").then((m) => ({ default: m.MoveSheet })));

export function PlacementHost() {
  const { envId, projectId } = useAppContext();
  const on = usePlacementOn();
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (status === "open" && was.current !== "open" && was.current !== "connecting") void readPlacement();
    was.current = status;
  }, [status]);
  // A second machine joining turns all of this on.
  useTopic(useIsAdmin() ? "nodes" : null, (ev) => {
    if (ev.kind === "node.changed") void readPlacement();
  });
  // Members hear about a silent machine only through what it did to their services.
  useTopic(on && envId && projectId ? `project.${projectId}` : null, (ev) => {
    if (ev.kind === "activity") void readEnvPlacement(envId!);
  });
  useTopic(on && envId ? `env.${envId}` : null, (ev) => {
    if (ev.kind === "deployment.updated") return void readEnvPlacement(envId!);
    if (ev.kind === "port.switch.updated" && ev.payload.case === "json") return tellSwitch(parseJsonBytes<PortSwitch>(ev.payload.value));
    if (ev.kind !== "volume.move.updated" || ev.payload.case !== "json") return;
    const m = parseJsonBytes<Move>(ev.payload.value);
    applyMove(m);
    if (isLive(m) || showEnd(m)) return;
    const end = moveEnd(m, Date.now());
    toast({ title: end.title, description: end.text, tone: end.ok ? "success" : m.cancelled ? "info" : "danger", action: { label: end.ok ? "Show" : "Try again", onClick: () => openMove(m.environmentId, m.volumeId) } });
  });

  const { open } = useMoveUi();
  // What was shown stays while the sheet slides out.
  const [last, setLast] = useState(open);
  if (open && open !== last) setLast(open);
  return <Suspense fallback={null}>{last && <MoveSheet key={last.volumeId} envId={last.envId} volumeId={last.volumeId} asked={last.to} seq={last.seq} open={!!open} onClose={closeMove} />}</Suspense>;
}
