// Opens Review for an environment: on its canvas when that is showing, else
// navigates there first and opens it once the canvas mounts.
import { getAppContext } from "@/app/context";
import { router } from "@/app/router";
import { canvasHandle } from "@/canvas/handle";
import { queryClient } from "@/app/queryClient";
import { qk } from "@/api/queries";
import type { Environment } from "@/api/types";

export function openReview(envId: string) {
  if (getAppContext().envId === envId && canvasHandle.get()) return canvasHandle.get()!.openReview();
  const env = queryClient.getQueryData<{ environments: Environment[] }>(qk.projects)?.environments.find((e) => e.id === envId);
  if (!env) return;
  void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: env.projectId, envId } }).then(() => {
    // The canvas registers its handle on mount; give it a few frames.
    let tries = 0;
    const tick = () => (getAppContext().envId === envId && canvasHandle.get() ? canvasHandle.get()!.openReview() : ++tries < 30 && requestAnimationFrame(tick));
    tick();
  });
}
