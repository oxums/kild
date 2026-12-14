import { useQuery } from "@tanstack/react-query";
import { isNoteId } from "@/canvas/notes";
import { useNavigate } from "@tanstack/react-router";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { setAppContext } from "@/app/context";
import { rememberLocation } from "@/app/last";
import { canvasRoute, type PanelTab } from "@/app/router";
import { CanvasView } from "@/canvas/CanvasView";
import { useSpring, useReduce } from "@/lib/motion";
import { useEnvLive } from "@/live/LiveProvider";
import { envQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { volumeIn } from "@/canvas/attach";
import { ServicePanel } from "@/panel/ServicePanel";
import { VolumePanel } from "@/panel/VolumePanel";
import { BucketPanel, useIsBucket } from "@/buckets/BucketPanel";
import { FilePanel } from "@/panel/files/FilePanel";
import { fileIn } from "@/panel/files/ops";
import { getSetting } from "@/settings/store";
import { SelectionPanel } from "./SelectionPanel";

export function parseViewport(vp?: string) {
  if (!vp) return undefined;
  const [x, y, zoom] = vp.split(",").map(Number);
  if (![x, y, zoom].every((n) => Number.isFinite(n)) || zoom! <= 0) return undefined;
  return { x: x!, y: y!, zoom: zoom! };
}

export function formatViewport(v: { x: number; y: number; zoom: number }) {
  return `${Math.round(v.x)},${Math.round(v.y)},${Math.round(v.zoom * 100) / 100}`;
}

export function CanvasPage() {
  const { projectId, envId } = canvasRoute.useParams();
  const search = canvasRoute.useSearch();
  const navigate = useNavigate({ from: canvasRoute.fullPath });
  const fullSelection = search.sel ? search.sel.split(",") : [];
  // Canvas notes (P2b) are selectable on the canvas but have no panel and are not action targets.
  const selection = fullSelection.filter((id) => !isNoteId(id));
  const tab: PanelTab = search.tab ?? "deployments";
  const spring = useSpring("gentle");
  const reduce = useReduce();
  // The viewport is read once from the URL; later changes only write it back.
  const [initialVp] = useState(() => parseViewport(search.vp));

  useEnvLive(envId);
  useEffect(() => rememberLocation(projectId, envId), [projectId, envId]);
  useEffect(() => {
    setAppContext({ projectId, envId, selection, tab, view: "canvas" });
  });

  const setSearch = (patch: Partial<typeof search>) =>
    void navigate({ search: (s) => ({ ...s, ...patch }), replace: true });

  const single = selection.length === 1 ? selection[0] : undefined;
  // A volume (its tab under a service, or its own card) opens the volume panel (D46).
  const isVolume = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => !!single && !!volumeIn(v, single) }).data ?? false;
  const isBucket = useIsBucket(envId, single);
  // A mounted file's tab opens the file panel (D24, D46).
  const isFile = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => !!single && !!fileIn(v, single) }).data ?? false;

  return (
    <div className="flex h-full gap-4">
      <div className="relative min-w-0 flex-1">
        <CanvasView
          envId={envId}
          selection={fullSelection}
          onSelectionChange={(ids) => setSearch({ sel: ids.length ? ids.join(",") : undefined })}
          viewport={initialVp}
          onViewportChange={(vp) => getSetting("ui.canvas.viewport_in_url") && setSearch({ vp: formatViewport(vp) })}
          onOpenResource={(id, t) => setSearch({ sel: id, tab: (t as PanelTab | undefined) ?? search.tab })}
        />
      </div>
      <AnimatePresence initial={false} mode="popLayout">
        {selection.length > 0 && (
          <motion.aside
            key={single ? (isFile ? "file" : isVolume ? "volume" : "panel") : "multi"}
            initial={{ opacity: 0, x: reduce ? 0 : 24 }}
            animate={{ opacity: 1, x: 0 }}
            exit={{ opacity: 0, x: reduce ? 0 : 24, transition: { duration: 0.12 } }}
            transition={spring}
            className="h-full shrink-0"
            style={{ width: "var(--k-panel-w, 440px)" }}
          >
            {single && isFile ? <FilePanel key={single} envId={envId} fileId={single} onClose={() => setSearch({ sel: undefined })} /> : single && isBucket ? <BucketPanel key={single} envId={envId} bucketId={single} tab={tab} onTabChange={(t) => setSearch({ tab: t as PanelTab })} onClose={() => setSearch({ sel: undefined })} /> : single && isVolume ? (
              <VolumePanel key={single} envId={envId} volumeId={single} onClose={() => setSearch({ sel: undefined })} />
            ) : single ? (
              <ServicePanel
                key={single}
                envId={envId}
                resourceId={single}
                tab={tab}
                onTabChange={(t) => setSearch({ tab: t as PanelTab })}
                onClose={() => setSearch({ sel: undefined })}
              />
            ) : (
              <SelectionPanel envId={envId} ids={selection} onClear={() => setSearch({ sel: undefined })} />
            )}
          </motion.aside>
        )}
      </AnimatePresence>
    </div>
  );
}
